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
	"os"
	"strconv"
	"sync"

	"github.com/awslabs/soci-snapshotter/ztoc/compression"
)

// READAHEAD_SPANS accepts 1–32. Other values disable readahead.
// Speculative work never queues behind the cap, and demand reads don't need a slot.
const maxReadAhead = 32

var aheadSlots = make(chan struct{}, maxReadAhead)

type readAhead struct {
	mu              sync.Mutex
	workers         sync.WaitGroup
	closed          bool
	window          int
	seen, predicted []bool
}

func newReadAhead(n int) *readAhead {
	w, _ := strconv.Atoi(os.Getenv("READAHEAD_SPANS"))
	if w < 1 || w > maxReadAhead {
		return nil
	}
	return &readAhead{window: w, seen: make([]bool, n), predicted: make([]bool, n)}
}

// Advance once per first demand, even if a speculative fetch already completed.
// A speculative read never itself extends the window.
func (m *SpanManager) advance(id compression.SpanID) {
	a := m.ahead
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.seen[id] {
		return
	}
	a.seen[id] = true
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
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.checkState(unrequested) {
				return
			}
			// Best effort: a failed fetch leaves the span available for a demand retry.
			_, _ = m.fetchAndCacheSpan(s.id, true)
		}()
	}
}

func (a *readAhead) stop() {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	a.workers.Wait()
}
