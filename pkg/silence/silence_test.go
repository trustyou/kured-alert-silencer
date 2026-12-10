package silence

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/smithy-go/ptr"
	"github.com/go-openapi/strfmt"
	"github.com/prometheus/alertmanager/api/v2/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/trustyou/kured-alert-silencer/pkg/kured"
)

// fakeAlertmanager follows the silence API of Alertmanager v0.35: a post with an ID updates in
// place only when the silence is active, the matchers are the same (in order) and startsAt is
// unchanged; otherwise the old one is expired and a new one created. An unknown ID is a 404.
type fakeAlertmanager struct {
	mu       sync.Mutex
	now      func() time.Time
	silences map[string]*models.GettableSilence
	order    []string
	nextID   int

	posts   int
	deletes int
	// postNotFound makes posts with these IDs answer 404, as an HA replica that has not received them
	postNotFound map[string]bool
	// postFailFor makes posts fail when a matcher has this value
	postFailFor string
	// listFails makes the silence list fail, as a foreign silence with several matcher sets does
	listFails bool
}

func newFakeAlertmanager(now func() time.Time) *fakeAlertmanager {
	return &fakeAlertmanager{now: now, silences: map[string]*models.GettableSilence{}, postNotFound: map[string]bool{}}
}

func (f *fakeAlertmanager) state(s *models.GettableSilence) string {
	now := f.now()
	switch {
	case !time.Time(*s.EndsAt).After(now):
		return models.SilenceStatusStateExpired
	case time.Time(*s.StartsAt).After(now):
		return models.SilenceStatusStatePending
	default:
		return models.SilenceStatusStateActive
	}
}

func dt(t time.Time) *strfmt.DateTime {
	d := strfmt.DateTime(t)
	return &d
}

func normaliseStored(matchers models.Matchers) models.Matchers {
	stored := models.Matchers{}
	for _, m := range matchers {
		c := *m
		if c.IsEqual == nil {
			c.IsEqual = ptr.Bool(true)
		}
		stored = append(stored, &c)
	}
	return stored
}

func sameMatchersInOrder(a, b models.Matchers) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if *a[i].Name != *b[i].Name || *a[i].Value != *b[i].Value || *a[i].IsRegex != *b[i].IsRegex || *a[i].IsEqual != *b[i].IsEqual {
			return false
		}
	}
	return true
}

// add stores a silence as if someone posted it, returning its ID
func (f *fakeAlertmanager) add(s models.Silence) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.insert(s)
}

func (f *fakeAlertmanager) insert(s models.Silence) string {
	f.nextID++
	id := fmt.Sprintf("00000000-0000-0000-0000-%012d", f.nextID)
	s.Matchers = normaliseStored(s.Matchers)
	if time.Time(*s.StartsAt).Before(f.now()) {
		s.StartsAt = dt(f.now())
	}
	f.silences[id] = &models.GettableSilence{ID: ptr.String(id), UpdatedAt: dt(f.now()), Status: &models.SilenceStatus{}, Silence: s}
	f.order = append(f.order, id)
	return id
}

func (f *fakeAlertmanager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v2/silences":
		if f.listFails {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode("silence has multiple matcher sets")
			return
		}
		list := models.GettableSilences{}
		for _, id := range f.order {
			s := *f.silences[id]
			state := f.state(&s)
			s.Status = &models.SilenceStatus{State: &state}
			list = append(list, &s)
		}
		_ = json.NewEncoder(w).Encode(list)

	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/silences":
		f.posts++
		var posted models.PostableSilence
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(err.Error())
			return
		}
		for _, m := range posted.Matchers {
			if f.postFailFor != "" && *m.Value == f.postFailFor {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode("refused by the test")
				return
			}
		}
		if !time.Time(*posted.EndsAt).After(f.now()) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode("end time can't be in the past")
			return
		}

		id := posted.ID
		if id != "" {
			previous, ok := f.silences[id]
			if !ok || f.postNotFound[id] {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode("silence not found")
				return
			}
			if f.state(previous) == models.SilenceStatusStateActive &&
				sameMatchersInOrder(previous.Matchers, normaliseStored(posted.Matchers)) &&
				time.Time(*previous.StartsAt).Unix() == time.Time(*posted.StartsAt).Unix() {
				previous.EndsAt = posted.EndsAt
				previous.Comment = posted.Comment
				previous.UpdatedAt = dt(f.now())
			} else {
				if f.state(previous) != models.SilenceStatusStateExpired {
					previous.EndsAt = dt(f.now())
				}
				id = f.insert(posted.Silence)
			}
		} else {
			id = f.insert(posted.Silence)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"silenceID": id})

	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v2/silence/"):
		f.deletes++
		id := strings.TrimPrefix(r.URL.Path, "/api/v2/silence/")
		s, ok := f.silences[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.state(s) != models.SilenceStatusStateExpired {
			s.EndsAt = dt(f.now())
			if time.Time(*s.StartsAt).After(f.now()) {
				s.StartsAt = dt(f.now())
			}
		}
		w.WriteHeader(http.StatusOK)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// silencesOf returns the silences of a node by state, from the records in their comments
func (f *fakeAlertmanager) silencesOf(node, state string) []models.GettableSilence {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := []models.GettableSilence{}
	for _, id := range f.order {
		s := f.silences[id]
		record, err := ParseRecord(*s.Comment)
		if err != nil || record.Node != node || (state != "" && f.state(s) != state) {
			continue
		}
		result = append(result, *s)
	}
	return result
}

type testEnv struct {
	t          *testing.T
	now        time.Time
	am         *fakeAlertmanager
	reconciler *Reconciler
	nodes      map[string]kured.NodeState
	nodeErr    error
}

const nodeScopedAndClusterWide = `[
	{"name": "node", "value": "{{.NodeName}}", "isRegex": false},
	[{"name": "alertname", "value": "OSDDown", "isRegex": false}, {"name": "node", "value": "{{.NodeName}}", "isRegex": false}],
	{"name": "alertname", "value": "ClusterHealthWarning", "isRegex": false}
]`

func newTestEnv(t *testing.T, matchersJSON string) *testEnv {
	env := &testEnv{t: t, now: lockCreated, nodes: map[string]kured.NodeState{}}
	env.am = newFakeAlertmanager(func() time.Time { return env.now })
	server := httptest.NewServer(env.am)
	t.Cleanup(server.Close)

	alertmanager, err := NewAlertmanagerClient(server.URL)
	require.NoError(t, err)
	config, err := ParseConfig(matchersJSON)
	require.NoError(t, err)

	env.reconciler = &Reconciler{
		Alertmanager: alertmanager,
		Config:       config,
		Timing:       timing,
		Now:          func() time.Time { return env.now },
		Nodes: func(_ context.Context, name string) (kured.NodeState, error) {
			if env.nodeErr != nil {
				return kured.NodeState{}, env.nodeErr
			}
			state, ok := env.nodes[name]
			if !ok {
				return kured.NodeState{Found: false}, nil
			}
			return state, nil
		},
	}
	return env
}

func (e *testEnv) pass(d time.Duration, locks ...kured.Lock) error {
	e.now = lockCreated.Add(d)
	return e.reconciler.Reconcile(context.Background(), locks)
}

func node1Lock() kured.Lock { return kured.Lock{NodeID: "node1", Created: lockCreated} }

func idsOf(silences []models.GettableSilence) []string {
	ids := []string{}
	for _, s := range silences {
		ids = append(ids, *s.ID)
	}
	return ids
}

func TestReconcileFollowsAReboot(t *testing.T) {
	env := newTestEnv(t, nodeScopedAndClusterWide)
	env.nodes["node1"] = nodeUp("boot-1")

	// lock seen: one silence per entry, until one lease
	require.NoError(t, env.pass(0, node1Lock()))
	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 3)
	ids := idsOf(active)
	for _, s := range active {
		assert.Equal(t, at(10*time.Minute), time.Time(*s.EndsAt))
		record, err := ParseRecord(*s.Comment)
		require.NoError(t, err)
		assert.Equal(t, "boot-1", record.BootID)
		assert.Equal(t, CreatedBy, *s.CreatedBy)
	}

	// cordoned: the record changes, the end does not move yet
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-1", Ready: true, Unschedulable: true, ReadyTransition: longAgo}
	require.NoError(t, env.pass(1*time.Minute, node1Lock()))
	posts := env.am.posts
	require.NoError(t, env.pass(90*time.Second, node1Lock()))
	assert.Equal(t, posts, env.am.posts, "nothing to write when the record is unchanged and the lease is long enough")

	// under half a lease left: extended in place, same IDs
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, ReadyTransition: at(6 * time.Minute)}
	require.NoError(t, env.pass(6*time.Minute, node1Lock()))
	active = env.am.silencesOf("node1", models.SilenceStatusStateActive)
	assert.ElementsMatch(t, ids, idsOf(active), "extension keeps the silence ID")
	for _, s := range active {
		assert.Equal(t, at(16*time.Minute), time.Time(*s.EndsAt))
	}

	// booted with a new bootID, not Ready yet: still in progress
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Unschedulable: true, ReadyTransition: at(6 * time.Minute)}
	require.NoError(t, env.pass(12*time.Minute, node1Lock()))
	active = env.am.silencesOf("node1", models.SilenceStatusStateActive)
	record, err := ParseRecord(*active[0].Comment)
	require.NoError(t, err)
	assert.Nil(t, record.RecoveredAt)

	// Ready and uncordoned by kured: recovered
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(19 * time.Minute)}
	require.NoError(t, env.pass(20*time.Minute, node1Lock()))
	active = env.am.silencesOf("node1", models.SilenceStatusStateActive)
	assert.ElementsMatch(t, ids, idsOf(active))
	record, err = ParseRecord(*active[0].Comment)
	require.NoError(t, err)
	require.NotNil(t, record.RecoveredAt)
	assert.Equal(t, at(19*time.Minute), *record.RecoveredAt, "recovery started when the node became Ready")

	// the last extension stops at the end of the recovery grace, where the silences run out,
	// the lock still held
	require.NoError(t, env.pass(26*time.Minute, node1Lock()))
	require.NoError(t, env.pass(30*time.Minute, node1Lock()))
	require.NoError(t, env.pass(35*time.Minute, node1Lock()))
	assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))
	expired := env.am.silencesOf("node1", models.SilenceStatusStateExpired)
	assert.ElementsMatch(t, ids, idsOf(expired), "the same three silences, never replaced")
	for _, s := range expired {
		assert.Equal(t, at(34*time.Minute), time.Time(*s.EndsAt))
	}

	// lock release delay: nothing comes back, even if the node goes NotReady
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", ReadyTransition: at(40 * time.Minute)}
	posts = env.am.posts
	require.NoError(t, env.pass(40*time.Minute, node1Lock()))
	require.NoError(t, env.pass(55*time.Minute, node1Lock()))
	assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))
	assert.Equal(t, posts, env.am.posts)

	// a silencer restarted now reads the records and does nothing either
	env.reconciler.ended = nil
	require.NoError(t, env.pass(56*time.Minute, node1Lock()))
	assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))
}

func TestReconcileFailedDrainEndsAtRelease(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodes["node1"] = nodeUp("boot-1")

	require.NoError(t, env.pass(0, node1Lock()))
	require.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 1)

	// kured gives up and releases the lock
	require.NoError(t, env.pass(5*time.Minute))
	assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))

	// and retries on the next period: a new lock, new silences
	retry := kured.Lock{NodeID: "node1", Created: at(time.Hour)}
	require.NoError(t, env.pass(time.Hour, retry))
	assert.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 1)
}

func TestReconcileExtendNotFoundCreates(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodes["node1"] = nodeUp("boot-1")

	require.NoError(t, env.pass(0, node1Lock()))
	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	original := *active[0].ID

	// an HA replica that has not received the silence answers 404 to the extension
	env.am.postNotFound[original] = true
	require.NoError(t, env.pass(6*time.Minute, node1Lock()))

	active = env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 2, "the original runs out on its own, a new one was created")
	var created models.GettableSilence
	for _, s := range active {
		if *s.ID != original {
			created = s
		}
	}
	assert.Equal(t, at(16*time.Minute), time.Time(*created.EndsAt))

	// the next pass sees two for the same entry: keeps the latest end, expires the other
	delete(env.am.postNotFound, original)
	require.NoError(t, env.pass(7*time.Minute, node1Lock()))
	active = env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	assert.Equal(t, *created.ID, *active[0].ID)
}

func TestReconcileLeavesOthersAlone(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodes["node1"] = nodeUp("boot-1")
	future := dt(at(3 * time.Hour))

	foreign := env.am.add(models.Silence{
		Matchers: models.Matchers{matcher("node", "node1", false)}, StartsAt: dt(lockCreated), EndsAt: future,
		CreatedBy: ptr.String("someone"), Comment: ptr.String("maintenance"),
	})
	legacy := env.am.add(models.Silence{
		Matchers: models.Matchers{matcher("node", "node1", false)}, StartsAt: dt(lockCreated), EndsAt: dt(at(10 * time.Minute)),
		CreatedBy: ptr.String(CreatedBy), Comment: ptr.String("Silencing during node reboot: node1"),
	})
	unreadable := env.am.add(models.Silence{
		Matchers: models.Matchers{matcher("node", "node1", false)}, StartsAt: dt(lockCreated), EndsAt: future,
		CreatedBy: ptr.String(CreatedBy), Comment: ptr.String("Silenced\n{\"node\":"),
	})

	require.NoError(t, env.pass(0, node1Lock()))

	byID := func(id string) *models.GettableSilence { return env.am.silences[id] }
	assert.Equal(t, models.SilenceStatusStateActive, env.am.state(byID(foreign)), "a person's silence is never touched")
	assert.Equal(t, *future, *byID(foreign).EndsAt)
	assert.Equal(t, models.SilenceStatusStateActive, env.am.state(byID(legacy)), "a 0.0.11 silence runs out on its own")
	assert.Equal(t, models.SilenceStatusStateExpired, env.am.state(byID(unreadable)), "an unreadable record fails toward paging")

	// the foreign and legacy silences are not read as "already silenced"
	assert.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 1)
}

func TestReconcileExpiresWhatIsNoLongerConfigured(t *testing.T) {
	env := newTestEnv(t, nodeScopedAndClusterWide)
	env.nodes["node1"] = nodeUp("boot-1")
	require.NoError(t, env.pass(0, node1Lock()))
	require.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 3)

	// the deployment drops the cluster-wide entry and restarts
	config, err := ParseConfig(`[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}, [{"name": "node", "value": "{{.NodeName}}", "isRegex": false}, {"name": "alertname", "value": "OSDDown", "isRegex": false}]]`)
	require.NoError(t, err)
	env.reconciler.Config = config
	require.NoError(t, env.pass(time.Minute, node1Lock()))

	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 2, "the reordered list entry is the same silence, the dropped entry is expired")
	for _, s := range active {
		assert.NotContains(t, Identity(s.Matchers), "ClusterHealthWarning")
	}
}

func TestReconcileEntriesAreIndependent(t *testing.T) {
	env := newTestEnv(t, nodeScopedAndClusterWide)
	env.nodes["node1"] = nodeUp("boot-1")
	env.am.postFailFor = "OSDDown"

	err := env.pass(0, node1Lock())
	assert.Error(t, err, "the failed write is reported")
	assert.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 2, "the other entries are created")

	env.am.postFailFor = ""
	require.NoError(t, env.pass(time.Minute, node1Lock()))
	assert.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 3, "the next pass catches up")
}

func TestReconcileDegradesWithoutNodeAccess(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodeErr = NodeForbidden(fmt.Errorf("nodes \"node1\" is forbidden"))

	require.NoError(t, env.pass(0, node1Lock()))
	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	id := *active[0].ID

	// extended while locked
	require.NoError(t, env.pass(6*time.Minute, node1Lock()))
	active = env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	assert.Equal(t, id, *active[0].ID)
	assert.Equal(t, at(16*time.Minute), time.Time(*active[0].EndsAt))

	// lock released: done
	require.NoError(t, env.pass(20*time.Minute))
	assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))
}

func TestReconcileNodeReadErrorDecidesNothing(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodes["node1"] = nodeUp("boot-1")
	require.NoError(t, env.pass(0, node1Lock()))

	// rebooted and recovered at +19m, kured releases the lock at once (no release delay)
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, ReadyTransition: at(5 * time.Minute)}
	require.NoError(t, env.pass(6*time.Minute, node1Lock()))
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Unschedulable: true, ReadyTransition: at(5 * time.Minute)}
	require.NoError(t, env.pass(12*time.Minute, node1Lock()))
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(19 * time.Minute)}
	require.NoError(t, env.pass(20*time.Minute))
	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)

	// a node read times out: no decision, the silence is neither ended nor extended
	env.nodeErr = fmt.Errorf("context deadline exceeded")
	posts, deletes := env.am.posts, env.am.deletes
	require.NoError(t, env.pass(21*time.Minute))
	assert.Equal(t, posts, env.am.posts)
	assert.Equal(t, deletes, env.am.deletes)
	assert.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 1)

	// readable again: the recovery grace still applies, up to recoveredAt + grace
	env.nodeErr = nil
	require.NoError(t, env.pass(26*time.Minute))
	active = env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	assert.Equal(t, at(34*time.Minute), time.Time(*active[0].EndsAt))
}

func TestReconcileEndedLockStaysEnded(t *testing.T) {
	config := `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`

	t.Run("lock gone while the silencer was down, then the node recovers before the cap", func(t *testing.T) {
		env := newTestEnv(t, config)
		env.nodes["node1"] = nodeUp("boot-1")
		require.NoError(t, env.pass(0, node1Lock()))

		// the silencer is down from +1m to +30m: the silence runs out at +10m, kured gives up
		// and releases the lock
		require.NoError(t, env.pass(30*time.Minute))
		assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))

		// the node reboots anyway and is Ready before the cap: nothing comes back
		env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(40 * time.Minute)}
		posts := env.am.posts
		require.NoError(t, env.pass(41*time.Minute))
		env.reconciler.ended = nil
		require.NoError(t, env.pass(42*time.Minute))
		assert.Equal(t, posts, env.am.posts)
		assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))
	})

	t.Run("cap reached while the lock is held: never re-created", func(t *testing.T) {
		env := newTestEnv(t, config)
		env.nodes["node1"] = nodeUp("boot-1")
		require.NoError(t, env.pass(0, node1Lock()))
		env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, ReadyTransition: at(5 * time.Minute)}
		for d := 5 * time.Minute; d <= 2*time.Hour; d += 5 * time.Minute {
			require.NoError(t, env.pass(d, node1Lock()))
		}
		assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), "the silences ran out at the cap")
		assert.Equal(t, RuleCapReached, env.reconciler.ended[keyOf("node1", lockCreated)])

		// the node comes back after the cap, the lock still held: nothing comes back
		env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(125 * time.Minute)}
		posts := env.am.posts
		require.NoError(t, env.pass(126*time.Minute, node1Lock()))
		env.reconciler.ended = nil
		require.NoError(t, env.pass(127*time.Minute, node1Lock()))
		assert.Equal(t, posts, env.am.posts)
	})

	t.Run("ended in this process: stays ended even if the decision would change", func(t *testing.T) {
		env := newTestEnv(t, config)
		env.nodes["node1"] = nodeUp("boot-1")
		require.NoError(t, env.pass(0, node1Lock()))

		// the silencer is down past a lease; back, it sees the node uncordoned without a reboot
		env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-1", Ready: true, Unschedulable: true, ReadyTransition: longAgo}
		require.NoError(t, env.pass(time.Minute, node1Lock()))
		env.nodes["node1"] = nodeUp("boot-1")
		require.NoError(t, env.pass(20*time.Minute, node1Lock()))
		assert.Equal(t, RuleUncordoned, env.reconciler.ended[keyOf("node1", lockCreated)])

		// the node then reboots under the same lock: not silenced again by this process
		env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(25 * time.Minute)}
		posts := env.am.posts
		require.NoError(t, env.pass(26*time.Minute, node1Lock()))
		assert.Equal(t, posts, env.am.posts)
	})

	t.Run("silencer down past a lease mid-reboot, lock held: silences resume", func(t *testing.T) {
		env := newTestEnv(t, config)
		env.nodes["node1"] = nodeUp("boot-1")
		require.NoError(t, env.pass(0, node1Lock()))

		env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-1", Unschedulable: true, ReadyTransition: at(5 * time.Minute)}
		require.NoError(t, env.pass(30*time.Minute, node1Lock()))
		assert.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 1)
	})

	t.Run("an ended lock is forgotten once it left the annotation and Alertmanager", func(t *testing.T) {
		env := newTestEnv(t, config)
		env.nodes["node1"] = nodeUp("boot-1")
		require.NoError(t, env.pass(0, node1Lock()))
		require.NoError(t, env.pass(5*time.Minute))
		require.Contains(t, env.reconciler.ended, keyOf("node1", lockCreated))

		// Alertmanager drops the expired silences after its retention
		env.am.mu.Lock()
		env.am.silences, env.am.order = map[string]*models.GettableSilence{}, nil
		env.am.mu.Unlock()
		require.NoError(t, env.pass(6*time.Minute))
		assert.Empty(t, env.reconciler.ended)
	})
}

func TestReconcileUpgradesOnceNodesAreReadable(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodeErr = NodeForbidden(fmt.Errorf("forbidden"))
	require.NoError(t, env.pass(0, node1Lock()))

	// the RBAC lands: the node is up, not rebooted yet, so its bootID is recorded
	env.nodeErr = nil
	env.nodes["node1"] = nodeUp("boot-1")
	require.NoError(t, env.pass(time.Minute, node1Lock()))
	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	record, err := ParseRecord(*active[0].Comment)
	require.NoError(t, err)
	assert.Equal(t, "boot-1", record.BootID)
}

func TestReconcileNodeGoneAndSuperseded(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodes["node1"] = nodeUp("boot-1")
	env.nodes["node2"] = nodeUp("boot-9")
	node2Lock := kured.Lock{NodeID: "node2", Created: lockCreated}

	require.NoError(t, env.pass(0, node1Lock(), node2Lock))
	require.Len(t, env.am.silencesOf("node1", models.SilenceStatusStateActive), 1)
	require.Len(t, env.am.silencesOf("node2", models.SilenceStatusStateActive), 1)

	// node2 is deleted from the cluster; node1 gets a newer lock
	delete(env.nodes, "node2")
	newer := kured.Lock{NodeID: "node1", Created: at(2 * time.Minute)}
	require.NoError(t, env.pass(2*time.Minute, newer, node2Lock))

	assert.Empty(t, env.am.silencesOf("node2", models.SilenceStatusStateActive))
	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	record, err := ParseRecord(*active[0].Comment)
	require.NoError(t, err)
	assert.True(t, at(2*time.Minute).Equal(record.LockCreated), "only the newer lock keeps a silence")
}

func TestReconcileBoundsEveryCall(t *testing.T) {
	t.Run("a node read gets a deadline of its own", func(t *testing.T) {
		env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
		env.nodes["node1"] = nodeUp("boot-1")
		env.reconciler.CallTimeout = time.Minute
		read := env.reconciler.Nodes
		var deadlines []time.Duration
		env.reconciler.Nodes = func(ctx context.Context, name string) (kured.NodeState, error) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "node read without a deadline")
			deadlines = append(deadlines, time.Until(deadline))
			return read(ctx, name)
		}
		require.NoError(t, env.pass(0, node1Lock()))
		require.NotEmpty(t, deadlines)
		for _, d := range deadlines {
			assert.LessOrEqual(t, d, time.Minute)
		}
	})

	t.Run("a hung Alertmanager does not hold up the pass", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(release) })
		alertmanager, err := NewAlertmanagerClient(server.URL)
		require.NoError(t, err)
		config, err := ParseConfig(`[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
		require.NoError(t, err)
		reconciler := &Reconciler{
			Alertmanager: alertmanager,
			Config:       config,
			Timing:       timing,
			Now:          func() time.Time { return lockCreated },
			Nodes: func(context.Context, string) (kured.NodeState, error) {
				return nodeUp("boot-1"), nil
			},
			CallTimeout: 100 * time.Millisecond,
		}

		start := time.Now()
		err = reconciler.Reconcile(context.Background(), []kured.Lock{node1Lock()})
		assert.Error(t, err)
		assert.Less(t, time.Since(start), 5*time.Second)
	})
}

func TestReconcileListErrorWritesNothing(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	env.nodes["node1"] = nodeUp("boot-1")
	env.am.listFails = true

	assert.Error(t, env.pass(0, node1Lock()))
	assert.Zero(t, env.am.posts)
	assert.Zero(t, env.am.deletes)
}

func TestReconcileRestartFallback(t *testing.T) {
	env := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)

	// the silencer starts after the node rebooted and became Ready at +10m
	env.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(10 * time.Minute)}
	require.NoError(t, env.pass(15*time.Minute, node1Lock()))
	active := env.am.silencesOf("node1", models.SilenceStatusStateActive)
	require.Len(t, active, 1)
	record, err := ParseRecord(*active[0].Comment)
	require.NoError(t, err)
	assert.Equal(t, at(10*time.Minute), *record.RecoveredAt)

	// grace over at +25m
	require.NoError(t, env.pass(25*time.Minute, node1Lock()))
	assert.Empty(t, env.am.silencesOf("node1", models.SilenceStatusStateActive))

	// started after the grace: nothing is created
	other := newTestEnv(t, `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]`)
	other.nodes["node1"] = kured.NodeState{Found: true, BootID: "boot-2", Ready: true, ReadyTransition: at(10 * time.Minute)}
	require.NoError(t, other.pass(30*time.Minute, node1Lock()))
	assert.Zero(t, other.am.posts)
}

func TestNewAlertmanagerClient(t *testing.T) {
	tests := []struct {
		name            string
		alertmanagerURL string
		expectErr       bool
	}{
		{"Valid URL", "http://localhost:9093", false},
		{"Invalid URL", ":", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewAlertmanagerClient(tt.alertmanagerURL)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, client)
			}
		})
	}
}
