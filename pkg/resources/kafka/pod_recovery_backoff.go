// Copyright 2026 Adobe. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kafka

import (
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

const (
	defaultPodRecoveryBaseDelay   = 10 * time.Second
	defaultPodRecoveryMaxDelay    = 5 * time.Minute
	defaultPodRecoveryResetWindow = 10 * time.Minute
)

type podRecoveryEntry struct {
	podUID      types.UID
	failures    int
	retryAfter  time.Time
	lastFailure time.Time
}

// PodRecoveryBackoff rate-limits repeated deletion of persistently failing broker pods
// while keeping the first recovery attempt immediate.
type PodRecoveryBackoff struct {
	mu          sync.Mutex
	entries     map[string]podRecoveryEntry
	baseDelay   time.Duration
	maxDelay    time.Duration
	resetWindow time.Duration
	now         func() time.Time
}

// NewPodRecoveryBackoff creates a PodRecoveryBackoff with kubelet-like exponential defaults.
func NewPodRecoveryBackoff() *PodRecoveryBackoff {
	return NewPodRecoveryBackoffWithClock(time.Now)
}

// NewPodRecoveryBackoffWithClock creates a PodRecoveryBackoff using the provided clock.
func NewPodRecoveryBackoffWithClock(now func() time.Time) *PodRecoveryBackoff {
	if now == nil {
		now = time.Now
	}
	return &PodRecoveryBackoff{
		entries:     make(map[string]podRecoveryEntry),
		baseDelay:   defaultPodRecoveryBaseDelay,
		maxDelay:    defaultPodRecoveryMaxDelay,
		resetWindow: defaultPodRecoveryResetWindow,
		now:         now,
	}
}

func brokerRecoveryKey(namespace, clusterName string, clusterUID types.UID, brokerID string) string {
	return namespace + "/" + clusterName + "/" + string(clusterUID) + "/" + brokerID
}

// AllowDelete reports whether the failed pod for key may be deleted now.
// The first failure is always allowed immediately; subsequent distinct failed pod UIDs
// back off exponentially (10s, 20s, 40s, ..., capped at 5m) until resetWindow (10m) elapses
// without a replacement or the broker's desired spec/config changes.
func (b *PodRecoveryBackoff) AllowDelete(key string, podUID types.UID) (bool, time.Duration) {
	if b == nil {
		return true, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now()
	entry, ok := b.entries[key]
	if ok && now.Sub(entry.lastFailure) >= b.resetWindow {
		delete(b.entries, key)
		ok = false
	}

	if !ok {
		b.entries[key] = podRecoveryEntry{
			podUID:      podUID,
			failures:    1,
			lastFailure: now,
		}
		return true, 0
	}

	if entry.podUID == podUID {
		if !entry.retryAfter.IsZero() && now.Before(entry.retryAfter) {
			return false, entry.retryAfter.Sub(now)
		}
		// Anchor resetWindow to the time deletion is actually allowed so the backoff wait
		// itself does not count toward the 10-minute healthy window.
		entry.retryAfter = time.Time{}
		entry.lastFailure = now
		b.entries[key] = entry
		return true, 0
	}

	failures := entry.failures + 1
	delay := b.delayForFailure(failures)
	b.entries[key] = podRecoveryEntry{
		podUID:      podUID,
		failures:    failures,
		retryAfter:  now.Add(delay),
		lastFailure: now,
	}
	return false, delay
}

// Reset clears failure history for a broker when its desired spec, config, or taint selector changes.
func (b *PodRecoveryBackoff) Reset(key string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.entries, key)
}

// PruneClusterBrokers deletes backoff entries for brokers no longer present in activeBrokerIDs
// and drops entries belonging to any previous cluster UID with the same namespace and name.
func (b *PodRecoveryBackoff) PruneClusterBrokers(namespace, clusterName string, clusterUID types.UID, activeBrokerIDs map[string]struct{}) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	clusterPrefix := namespace + "/" + clusterName + "/"
	uidPrefix := clusterPrefix + string(clusterUID) + "/"
	for key := range b.entries {
		if !strings.HasPrefix(key, clusterPrefix) {
			continue
		}
		brokerID, sameUID := strings.CutPrefix(key, uidPrefix)
		if !sameUID {
			delete(b.entries, key)
			continue
		}
		if _, active := activeBrokerIDs[brokerID]; !active {
			delete(b.entries, key)
		}
	}
}

// DeleteCluster removes all backoff state for a deleted KafkaCluster regardless of UID.
func (b *PodRecoveryBackoff) DeleteCluster(namespace, clusterName string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	clusterPrefix := namespace + "/" + clusterName + "/"
	for key := range b.entries {
		if strings.HasPrefix(key, clusterPrefix) {
			delete(b.entries, key)
		}
	}
}

func (b *PodRecoveryBackoff) delayForFailure(failures int) time.Duration {
	delay := b.baseDelay
	for i := 2; i < failures && delay < b.maxDelay; i++ {
		delay *= 2
		if delay > b.maxDelay {
			delay = b.maxDelay
		}
	}
	return delay
}
