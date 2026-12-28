/*
Copyright 2026.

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

package decision

import (
	"slices"
	"time"
)

const (
	historyBuckets = 24
	minBucketWidth = time.Minute
)

// bucket is the highest usage seen in one slice of the optimization window.
type bucket struct {
	index int64
	peak  int64
}

// history holds the usage peaks of one container resource, oldest first.
type history []bucket

func bucketWidth(window time.Duration) time.Duration {
	return max(window/historyBuckets, minBucketWidth)
}

func bucketIndex(at time.Time, window time.Duration) int64 {
	return at.UnixNano() / int64(bucketWidth(window))
}

// add returns the history with the usage recorded. The receiver is not modified.
func (h history) add(at time.Time, usage int64, window time.Duration) history {
	index := bucketIndex(at, window)
	out := slices.Clone(h)
	for i := range out {
		if out[i].index == index {
			out[i].peak = max(out[i].peak, usage)
			return out
		}
	}
	out = append(out, bucket{index, usage})
	slices.SortFunc(out, func(a, b bucket) int { return int(a.index - b.index) })
	return out
}

// prune drops what is older than the window.
func (h history) prune(now time.Time, window time.Duration) history {
	oldest := bucketIndex(now, window) - bucketCount(window)
	return slices.DeleteFunc(slices.Clone(h), func(b bucket) bool { return b.index < oldest })
}

// peak returns the highest usage of the window. It is not known unless every slice
// of the window was observed: load during a gap would have gone unnoticed.
func (h history) peak(now time.Time, window time.Duration) (int64, bool) {
	current, count := bucketIndex(now, window), bucketCount(window)
	var peak, complete int64
	for _, b := range h {
		if b.index < current-count {
			continue
		}
		peak = max(peak, b.peak)
		if b.index < current {
			complete++
		}
	}
	return peak, complete >= count
}

func bucketCount(window time.Duration) int64 {
	width := bucketWidth(window)
	return int64((window + width - 1) / width)
}
