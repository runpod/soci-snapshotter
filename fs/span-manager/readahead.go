/*
   Copyright The Soci Snapshotter Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package spanmanager

import (
	"context"
	"io"
	"sync"

	"github.com/awslabs/soci-snapshotter/config"
	commonmetrics "github.com/awslabs/soci-snapshotter/fs/metrics/common"
	"github.com/awslabs/soci-snapshotter/ztoc/compression"
)

// Speculative work never queues behind the cap, and demand reads don't need a slot.
var aheadSlots = make(chan struct{}, config.MaxReadaheadSpans)

// Readahead configures speculative reads. Reader must honor cancellation when
// the span manager closes. With zero Spans, Reader is never called.
type Readahead struct {
	Spans  int
	Reader func(context.Context) io.ReaderAt
}

type readAhead struct {
	mu              sync.Mutex
	workers         sync.WaitGroup
	ctx             context.Context
	cancel          context.CancelFunc
	reader          io.ReaderAt
	window          int
	seen, predicted []bool
}

func newReadAhead(n int, cfg Readahead) *readAhead {
	if cfg.Spans < 1 || cfg.Spans > config.MaxReadaheadSpans {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &readAhead{
		ctx: ctx, cancel: cancel, reader: cfg.Reader(ctx),
		window: cfg.Spans, seen: make([]bool, n), predicted: make([]bool, n),
	}
}

// Advance once per first demand, even if a speculative fetch already completed.
// A speculative read never itself extends the window.
func (m *SpanManager) advance(id compression.SpanID) {
	a := m.ahead
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.seen[id] {
		return
	}
	a.seen[id] = true
	if a.predicted[id] {
		commonmetrics.IncOperationCount(commonmetrics.ReadaheadDemandCount, m.layerSha)
	}
	for j := int(id) + 1; j < len(m.spans) && j <= int(id)+a.window; j++ {
		if a.seen[j] || a.predicted[j] || !m.spans[j].checkState(unrequested) {
			continue
		}
		select {
		case aheadSlots <- struct{}{}:
		default:
			return
		}
		a.predicted[j] = true
		a.workers.Add(1)
		go func() {
			defer a.workers.Done()
			defer func() { <-aheadSlots }()
			s := m.spans[j]
			// Never wait behind a demand read or another fetch during shutdown.
			if !s.mu.TryLock() {
				return
			}
			defer s.mu.Unlock()
			if a.ctx.Err() != nil || !s.checkState(unrequested) {
				return
			}
			// Best effort: a failed fetch leaves the span available for a demand retry.
			commonmetrics.IncOperationCount(commonmetrics.ReadaheadFetchCount, m.layerSha)
			if _, err := m.fetchAndCacheSpan(a.reader, s.id, true); err != nil && a.ctx.Err() == nil {
				commonmetrics.IncOperationCount(commonmetrics.ReadaheadFailureCount, m.layerSha)
			}
		}()
	}
}

func (a *readAhead) stop() {
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	a.workers.Wait()
}
