/*
Copyright 2025 The RBG Authors.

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

package workloads

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"io"
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/lru"
)

// preCheckWarningCapacity bounds how many objects keep a suppression entry. It is sized for
// the working set of objects that are invalid at the same time, not for every object the
// controller has ever seen: an entry is dropped as soon as its object is valid again or is
// deleted, so the cache only grows with the number of objects failing preCheck concurrently.
const preCheckWarningCapacity = 4096

// preCheckWarningCache remembers the last preCheck warning batch emitted for each object, so a
// retry of the same failure stays quiet while a changed failure is still reported.
//
// It is deliberately in memory and best effort: a restart, a leader change or eviction can
// replay a warning. The durable diagnostic is the Progressing condition the caller writes, and
// this cache exists only to keep repeated Events out of the log. Keeping the identity here
// rather than reading it back out of the condition message also means the user-facing
// aggregation text can change without changing when warnings fire.
type preCheckWarningCache struct {
	mu      sync.Mutex
	entries *lru.Cache
}

// warningIdentity is what makes two failures the same: the generation the object had, and a
// digest over the stable text of every warning in the batch.
type warningIdentity struct {
	generation int64
	digest     [sha256.Size]byte
}

// shouldEmit reports whether the batch is new for this object, and records it as the last
// emitted batch when it is. Lookup, comparison and replacement happen under one lock so two
// concurrent reconciles of the same object cannot both emit.
func (c *preCheckWarningCache) shouldEmit(
	uid types.UID, generation int64, events []preCheckEvent,
) bool {
	if len(events) == 0 {
		return false
	}
	if uid == "" {
		// Without a UID there is nothing to key an entry on, and sharing one between
		// unidentified objects would suppress a warning that belongs to another object.
		return true
	}
	next := warningIdentity{generation: generation, digest: warningDigest(events)}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = lru.New(preCheckWarningCapacity)
	}
	if previous, ok := c.entries.Get(uid); ok && previous == next {
		return false
	}
	c.entries.Add(uid, next)
	return true
}

// forget drops the entry for an object that is valid again or gone, so the same failure is
// reported again if it returns.
func (c *preCheckWarningCache) forget(uid types.UID) {
	if uid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries != nil {
		c.entries.Remove(uid)
	}
}

// warningDigest hashes the batch's stable text. Each field is written with a length prefix so
// two different batches cannot produce the same byte stream by shifting text across a field
// boundary, which role names and validation errors full of separators would otherwise allow.
func warningDigest(events []preCheckEvent) [sha256.Size]byte {
	h := sha256.New()
	for _, event := range events {
		writeLengthPrefixed(h, event.reason)
		writeLengthPrefixed(h, event.message)
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
}

func writeLengthPrefixed(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	// hash.Hash cannot fail, so the two writes' results are deliberately dropped.
	_, _ = h.Write(n[:])
	_, _ = io.WriteString(h, s)
}
