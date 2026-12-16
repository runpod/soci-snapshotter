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
	"compress/gzip"
	"context"
	"io"
	"strconv"
	"testing"

	"github.com/awslabs/soci-snapshotter/cache"
	"github.com/awslabs/soci-snapshotter/config"
	commonmetrics "github.com/awslabs/soci-snapshotter/fs/metrics/common"
	"github.com/awslabs/soci-snapshotter/util/testutil"
	"github.com/awslabs/soci-snapshotter/ztoc"
	"github.com/awslabs/soci-snapshotter/ztoc/compression"
	"github.com/opencontainers/go-digest"
)

func TestReadAhead(t *testing.T) {
	// Gzip checkpoints fall on block boundaries, so allow extra space between spans.
	const size = 65536
	data := testutil.NewTestRand(t).RandomByteData(3 * config.MaxReadaheadSpans * size)
	toc, layer, err := ztoc.BuildZtocReader(t, []testutil.TarEntry{testutil.File("image", string(data))}, gzip.BestSpeed, size)
	if err != nil {
		t.Fatal(err)
	}
	if toc.MaxSpanID < config.MaxReadaheadSpans+2 {
		t.Fatalf("test layer too short: last span %d", toc.MaxSpanID)
	}
	for _, window := range []int{0, 1, 2, 4, 8, 16, 32} {
		t.Run(strconv.Itoa(window), func(t *testing.T) {
			r := io.NewSectionReader(layer, 0, layer.Size())
			layerTOC := *toc // New clears the checkpoints after loading them.
			ahead := Readahead{Spans: window, Reader: func(context.Context) io.ReaderAt { return r }}
			m, err := NewWithReadahead(&layerTOC, r, cache.NewMemoryCache(), 0, digest.FromString("layer"), ahead)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			demand := func(id compression.SpanID) {
				t.Helper()
				s := m.spans[id]
				rd, err := m.GetContents(s.startUncompOffset, s.startUncompOffset+1)
				if err != nil {
					t.Fatal(err)
				}
				defer rd.Close()
				var b [1]byte
				if _, err = io.ReadFull(rd, b[:]); err != nil {
					t.Fatal(err)
				}
			}
			demand(0)
			if window == 0 {
				if m.ahead != nil || !m.spans[1].checkState(unrequested) {
					t.Fatal("unexpected speculation")
				}
				return
			}
			a := m.ahead
			a.workers.Wait()
			if !m.spans[a.window].checkState(uncompressed) || !m.spans[a.window+1].checkState(unrequested) {
				t.Fatal("speculation did not stop at the window")
			}
			hits := func() float64 {
				return commonmetrics.GetOperationCount(commonmetrics.ReadaheadDemandCount, m.layerSha)
			}
			before := hits()
			demand(1) // A prefetched hit advances the window, but only once.
			demand(1)
			a.workers.Wait()
			if got := hits() - before; got != 1 {
				t.Fatalf("repeated demand for one prefetched span counted %v hits", got)
			}
			if !m.spans[1+a.window].checkState(uncompressed) || !m.spans[2+a.window].checkState(unrequested) {
				t.Fatal("cached demand did not advance correctly")
			}
			// A checkpoint at the end of the gzip stream can be empty.
			// Use the span containing the archive's last actual byte.
			last := m.zinfo.UncompressedOffsetToSpanID(toc.UncompressedArchiveSize - 1)
			// A scheduled worker that skipped a busy span did not populate the cache.
			m.spans[last-1].mu.Lock()
			demand(last - 2)
			a.workers.Wait()
			m.spans[last-1].mu.Unlock()
			before = hits()
			demand(last - 1)
			if hits() != before {
				t.Fatal("skipped readahead counted as a hit")
			}
			demand(last)
			demand(5)
			m.Close()
			if len(aheadSlots) != 0 {
				t.Fatal("speculation still active after close")
			}
		})
	}
}
