package kured_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/trustyou/kured-alert-silencer/pkg/kured"

	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const KuredNodeLockAnnotation string = "weave.works/kured-node-lock"

func TestParseLocks(t *testing.T) {
	tests := []struct {
		name            string
		annotationValue string
		want            []kured.Lock
	}{
		{
			name:            "single node ID",
			annotationValue: `{"nodeID":"kind-control-plane2","metadata":{"unschedulable":false},"created":"2024-05-31T06:31:37.441623522Z","TTL":0}`,
			want: []kured.Lock{
				{NodeID: "kind-control-plane2", Created: time.Date(2024, time.May, 31, 6, 31, 37, 441623522, time.UTC)},
			},
		},
		{
			name:            "single node ID already cordoned, with TTL",
			annotationValue: `{"nodeID":"kind-worker","metadata":{"unschedulable":true},"created":"2024-05-31T06:31:37Z","TTL":600000000000}`,
			want: []kured.Lock{
				{NodeID: "kind-worker", Created: time.Date(2024, time.May, 31, 6, 31, 37, 0, time.UTC), TTL: 10 * time.Minute, UnschedulableBefore: true},
			},
		},
		{
			name:            "old lock is still returned",
			annotationValue: `{"nodeID":"kind-control-plane2","metadata":{"unschedulable":false},"created":"2024-05-30T00:00:00.000000000Z","TTL":0}`,
			want: []kured.Lock{
				{NodeID: "kind-control-plane2", Created: time.Date(2024, time.May, 30, 0, 0, 0, 0, time.UTC)},
			},
		},
		{
			name:            "multiple node IDs",
			annotationValue: `{"maxOwners":2,"locks":[{"nodeID":"kind-worker2","metadata":{"unschedulable":false},"created":"2024-05-31T06:31:32.735905893Z","TTL":0},{"nodeID":"kind-control-plane","metadata":{"unschedulable":true},"created":"2024-05-31T06:31:49.868231413Z","TTL":0}]}`,
			want: []kured.Lock{
				{NodeID: "kind-worker2", Created: time.Date(2024, time.May, 31, 6, 31, 32, 735905893, time.UTC)},
				{NodeID: "kind-control-plane", Created: time.Date(2024, time.May, 31, 6, 31, 49, 868231413, time.UTC), UnschedulableBefore: true},
			},
		},
		{
			name:            "multi lock with no owner",
			annotationValue: `{"maxOwners":2,"locks":[]}`,
			want:            []kured.Lock{},
		},
		{
			name:            "manual lock",
			annotationValue: `{"nodeID":"manual"}`,
			want:            []kured.Lock{},
		},
		{
			name:            "empty annotation",
			annotationValue: ``,
			want:            []kured.Lock{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := &v1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						KuredNodeLockAnnotation: tt.annotationValue,
					},
				},
			}

			result, err := kured.ParseLocks(ds, KuredNodeLockAnnotation)
			require.NoError(t, err)
			require.Len(t, result, len(tt.want))
			for i := range tt.want {
				require.Equal(t, tt.want[i].NodeID, result[i].NodeID)
				require.True(t, tt.want[i].Created.Equal(result[i].Created))
				require.Equal(t, tt.want[i].TTL, result[i].TTL)
				require.Equal(t, tt.want[i].UnschedulableBefore, result[i].UnschedulableBefore)
			}
		})
	}
}

func TestParseLocksNoAnnotation(t *testing.T) {
	ds := &v1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

	result, err := kured.ParseLocks(ds, KuredNodeLockAnnotation)
	require.NoError(t, err)
	require.Equal(t, []kured.Lock{}, result)
}

func TestParseLocksInvalid(t *testing.T) {
	ds := &v1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{KuredNodeLockAnnotation: `{not json`}}}

	_, err := kured.ParseLocks(ds, KuredNodeLockAnnotation)
	require.Error(t, err)
}

func TestLockExpired(t *testing.T) {
	created := time.Date(2024, time.May, 31, 6, 0, 0, 0, time.UTC)

	require.False(t, kured.Lock{Created: created}.Expired(created.Add(24*time.Hour)), "TTL 0 never expires")
	require.False(t, kured.Lock{Created: created, TTL: time.Hour}.Expired(created.Add(59*time.Minute)))
	require.True(t, kured.Lock{Created: created, TTL: time.Hour}.Expired(created.Add(time.Hour)))
}

func TestNodeStateFromNode(t *testing.T) {
	transition := time.Date(2024, time.May, 31, 6, 40, 0, 0, time.UTC)
	node := &corev1.Node{
		Spec: corev1.NodeSpec{Unschedulable: true},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{BootID: "boot-1"},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(transition)},
			},
		},
	}

	state := kured.NodeStateFromNode(node)
	require.Equal(t, kured.NodeState{
		Found:           true,
		BootID:          "boot-1",
		Ready:           true,
		ReadyTransition: transition,
		Unschedulable:   true,
	}, state)

	node.Status.Conditions[1].Status = corev1.ConditionUnknown
	require.False(t, kured.NodeStateFromNode(node).Ready)
}
