package kured

import (
	"encoding/json"
	"time"

	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// this can be extracted from "github.com/kubereboot/kured/pkg/daemonsetlock"
type lockMetadata struct {
	Unschedulable bool `json:"unschedulable"`
}

// this can be extracted from "github.com/kubereboot/kured/pkg/daemonsetlock"
type lockAnnotationValue struct {
	NodeID   string        `json:"nodeID"`
	Metadata *lockMetadata `json:"metadata,omitempty"`
	Created  time.Time     `json:"created"`
	TTL      time.Duration `json:"TTL"`
}

// this can be extracted from "github.com/kubereboot/kured/pkg/daemonsetlock"
type multiLockAnnotationValue struct {
	MaxOwners       int                   `json:"maxOwners"`
	LockAnnotations []lockAnnotationValue `json:"locks"`
}

// Lock is one kured reboot lock held by a node
type Lock struct {
	NodeID  string
	Created time.Time
	TTL     time.Duration
	// UnschedulableBefore is true when the node was already cordoned when kured took the lock,
	// so kured will not uncordon it after the reboot
	UnschedulableBefore bool
}

// Expired reports whether the lock is past its TTL (kured --lock-ttl). A TTL of 0 never expires.
func (l Lock) Expired(now time.Time) bool {
	return l.TTL > 0 && !now.Before(l.Created.Add(l.TTL))
}

type TimeProvider func() time.Time

func toLock(v lockAnnotationValue) Lock {
	lock := Lock{NodeID: v.NodeID, Created: v.Created, TTL: v.TTL}
	if v.Metadata != nil {
		lock.UnschedulableBefore = v.Metadata.Unschedulable
	}
	return lock
}

// ParseLocks returns every lock recorded in the kured lock annotation of the DaemonSet, in both
// the single-lock and the multi-lock (kured --concurrency) formats. A manual lock
// (nodeID "manual") is not a reboot and is skipped.
func ParseLocks(ds *v1.DaemonSet, annotation string) ([]Lock, error) {
	locks := []Lock{}

	value, ok := ds.Annotations[annotation]
	if !ok || value == "" {
		return locks, nil
	}

	multiLock := &multiLockAnnotationValue{}
	if err := json.Unmarshal([]byte(value), multiLock); err != nil {
		return nil, err
	}

	if len(multiLock.LockAnnotations) > 0 {
		for _, lock := range multiLock.LockAnnotations {
			if lock.NodeID != "" && lock.NodeID != "manual" {
				locks = append(locks, toLock(lock))
			}
		}
		return locks, nil
	}

	singleLock := &lockAnnotationValue{}
	if err := json.Unmarshal([]byte(value), singleLock); err != nil {
		return nil, err
	}

	if singleLock.NodeID != "" && singleLock.NodeID != "manual" {
		locks = append(locks, toLock(*singleLock))
	}
	return locks, nil
}

// NodeState is what the silencer needs to know about a node to follow its reboot
type NodeState struct {
	// Found is false when the Node object does not exist
	Found bool
	// Unknown is true when the Node object could not be read for lack of permission (D8)
	Unknown bool
	// BootID is status.nodeInfo.bootID, changed by every reboot
	BootID string
	// Ready is true when the Ready condition is True
	Ready bool
	// ReadyTransition is the lastTransitionTime of the Ready condition
	ReadyTransition time.Time
	// Unschedulable is spec.unschedulable (cordoned)
	Unschedulable bool
}

// NodeStateFromNode extracts the NodeState from a Node object
func NodeStateFromNode(node *corev1.Node) NodeState {
	state := NodeState{
		Found:         true,
		BootID:        node.Status.NodeInfo.BootID,
		Unschedulable: node.Spec.Unschedulable,
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			state.Ready = condition.Status == corev1.ConditionTrue
			state.ReadyTransition = condition.LastTransitionTime.Time
		}
	}
	return state
}
