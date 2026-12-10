package silence

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/aws/smithy-go/ptr"
	"github.com/go-openapi/strfmt"
	"github.com/prometheus/alertmanager/api/v2/client"
	"github.com/prometheus/alertmanager/api/v2/client/silence"
	"github.com/prometheus/alertmanager/api/v2/models"
	"github.com/trustyou/kured-alert-silencer/pkg/kured"
)

// create client.AlertmanagerAPI from alertmanagerURL
func NewAlertmanagerClient(alertmanagerURL string) (*client.AlertmanagerAPI, error) {
	u, err := url.Parse(alertmanagerURL)
	if err != nil {
		return nil, err
	}

	scheme := u.Scheme
	host := u.Host

	log.Debugf("Alertmanager scheme: %s", scheme)
	log.Debugf("Alertmanager host: %s", host)
	config := client.DefaultTransportConfig().WithSchemes([]string{scheme}).WithHost(host)

	alertmanager := client.NewHTTPClientWithConfig(nil, config)
	return alertmanager, nil
}

// ownSilence is a silence created by this tool, with its record
type ownSilence struct {
	id       string
	startsAt *strfmt.DateTime
	endsAt   time.Time
	matchers models.Matchers
	identity string
	active   bool
	record   Record
}

func (s ownSilence) fields() log.Fields {
	return log.Fields{"silence": s.id, "node": s.record.Node, "matchers": s.identity}
}

// DefaultCallTimeout bounds one call to the Kubernetes API or to Alertmanager
const DefaultCallTimeout = 10 * time.Second

// NodeGetter reads the state of a node. It returns an error matching IsNodeForbidden when the
// node cannot be read for lack of permission.
type NodeGetter func(ctx context.Context, name string) (kured.NodeState, error)

// Reconciler keeps the silences of each kured lock in line with ADR-0001
type Reconciler struct {
	Alertmanager *client.AlertmanagerAPI
	Config       *Config
	Timing       Timing
	Nodes        NodeGetter
	Now          kured.TimeProvider
	// CallTimeout bounds every Alertmanager call and node read of a pass, so one stale
	// connection cannot hold up the single reconcile loop; zero means DefaultCallTimeout
	CallTimeout time.Duration

	// ended remembers the locks that ended in this process: they stay ended even when none of
	// their silences was active to carry done, and their end is logged once
	ended map[recordKey]Rule
}

// callContext derives the context of one call from the context of the pass
func (r *Reconciler) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := r.CallTimeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// lockState gathers what is known of one lock this pass
type lockState struct {
	key      recordKey
	node     string
	created  time.Time
	lock     *kured.Lock
	silences []ownSilence
}

// Reconcile runs one pass over the current kured locks and the silences this tool owns
func (r *Reconciler) Reconcile(ctx context.Context, locks []kured.Lock) error {
	if r.ended == nil {
		r.ended = map[recordKey]Rule{}
	}
	now := r.Now()

	own, unreadable, err := r.listOwnSilences(ctx)
	if err != nil {
		return fmt.Errorf("listing silences failed, no silence is extended this pass: %w", err)
	}

	errs := 0
	for _, s := range unreadable {
		if s.active {
			log.WithField("silence", s.id).Warn("own silence with an unreadable record, expiring it")
			if err := r.expire(ctx, s.id); err != nil {
				log.WithError(err).WithField("silence", s.id).Error("failed to expire silence")
				errs++
			}
		}
	}

	states := map[recordKey]*lockState{}
	currentLock := map[string]recordKey{}
	for i := range locks {
		lock := locks[i]
		key := keyOf(lock.NodeID, lock.Created)
		states[key] = &lockState{key: key, node: lock.NodeID, created: lock.Created, lock: &lock}
		currentLock[lock.NodeID] = key
	}
	for _, s := range own {
		key := s.record.key()
		state, ok := states[key]
		if !ok {
			state = &lockState{key: key, node: s.record.Node, created: s.record.LockCreated}
			states[key] = state
		}
		state.silences = append(state.silences, s)
	}

	keys := make([]recordKey, 0, len(states))
	for key := range states {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].node != keys[j].node {
			return keys[i].node < keys[j].node
		}
		return keys[i].lockCreated < keys[j].lockCreated
	})

	// Forget ended locks that left both the annotation and Alertmanager
	for key := range r.ended {
		if _, ok := states[key]; !ok {
			delete(r.ended, key)
		}
	}

	nodes := map[string]nodeRead{}
	for _, key := range keys {
		state := states[key]
		logger := log.WithFields(log.Fields{"node": state.node, "lockCreated": state.created.UTC().Format(time.RFC3339Nano)})

		records := make([]Record, 0, len(state.silences))
		for _, s := range state.silences {
			records = append(records, s.record)
		}
		merged := mergeRecords(records)
		active := false
		for _, s := range state.silences {
			active = active || s.active
		}
		lockHeld := state.lock != nil && !state.lock.Expired(now)

		var decision Decision
		current, hasCurrent := currentLock[state.node]
		endedRule, ended := r.ended[key]
		switch {
		case merged == nil && state.lock == nil:
			continue
		case merged != nil && merged.Done:
			// D1 rule 1, decided before reading the node
			decision = Decision{Action: ActionNothing, Rule: RuleAlreadyDone, Record: *merged}
		case ended:
			// Ended earlier in this process, possibly with no silence active to carry done
			record := Record{Node: state.node, LockCreated: state.created}
			if merged != nil {
				record = *merged
			}
			record.Done = true
			decision = Decision{Action: ActionExpire, Rule: endedRule, Record: record}
		case merged != nil && !active && !lockHeld:
			// Every silence of the lock ran out and the lock is gone: it ended while no silence
			// was active to carry done (the silencer was down for longer than a lease, or its
			// last pass ended a lock whose silences had just run out). Never silenced again.
			decision = Decision{Action: ActionNothing, Rule: RuleRanOut, Record: *merged}
		case hasCurrent && current != key:
			record := Record{Node: state.node, LockCreated: state.created}
			if merged != nil {
				record = *merged
			}
			record.Done = true
			decision = Decision{Action: ActionExpire, Rule: RuleSupersededBy, Record: record}
		default:
			read, ok := nodes[state.node]
			if !ok {
				read = r.readNode(ctx, state.node)
				nodes[state.node] = read
			}
			if read.err != nil {
				// No decision this pass: the silences stay as they are, the lease bounds them
				logger.WithError(read.err).Error("failed to read the node, no decision for this lock this pass")
				continue
			}
			decision = Decide(Input{
				Node:        state.node,
				LockCreated: state.created,
				Lock:        state.lock,
				NodeState:   read.state,
				Record:      merged,
				Now:         now,
				Timing:      r.Timing,
			})
		}

		logger.WithFields(log.Fields{"action": decision.Action, "rule": decision.Rule, "until": decision.Until}).Debug("decision")
		errs += r.apply(ctx, logger, state, decision, now)
	}

	if errs > 0 {
		return fmt.Errorf("%d silence writes failed this pass", errs)
	}
	return nil
}

// nodeRead is the outcome of reading one node, once per pass
type nodeRead struct {
	state kured.NodeState
	err   error
}

// readNode reads a node. Only a missing permission degrades (D8): any other error is returned,
// and no decision is taken on that node this pass.
func (r *Reconciler) readNode(ctx context.Context, name string) nodeRead {
	callCtx, cancel := r.callContext(ctx)
	defer cancel()
	state, err := r.Nodes(callCtx, name)
	if err != nil {
		if IsNodeForbidden(err) {
			log.WithError(err).WithField("node", name).Warn(
				"cannot read the node: degraded to extending silences while the lock is held, up to the cap. Grant get on nodes")
			return nodeRead{state: kured.NodeState{Unknown: true}}
		}
		return nodeRead{err: err}
	}
	return nodeRead{state: state}
}

// apply carries out a decision for one lock, entry by entry; it returns the number of failed writes
func (r *Reconciler) apply(ctx context.Context, logger *log.Entry, state *lockState, decision Decision, now time.Time) int {
	errs := 0
	active := []ownSilence{}
	for _, s := range state.silences {
		if s.active {
			active = append(active, s)
		}
	}

	switch decision.Action {
	case ActionNothing:
		// Done: a silence still active came back (an HA replica replaying an extension)
		for _, s := range active {
			logger.WithFields(s.fields()).Info("lock is done, expiring a silence that came back")
			if err := r.expire(ctx, s.id); err != nil {
				logger.WithError(err).WithFields(s.fields()).Error("failed to expire silence")
				errs++
			}
		}

	case ActionExpire:
		if _, ok := r.ended[state.key]; !ok {
			logger.WithField("rule", decision.Rule).Info("lock ended")
			r.ended[state.key] = decision.Rule
		}
		for _, s := range active {
			errs += r.markDoneAndExpire(ctx, logger, s, decision.Record)
		}

	case ActionCreate, ActionExtend:
		errs += r.keepSilences(ctx, logger, state, active, decision, now)
	}
	return errs
}

// keepSilences reconciles each configured entry on its own, so a failed write for one entry
// does not skip the others
func (r *Reconciler) keepSilences(ctx context.Context, logger *log.Entry, state *lockState, active []ownSilence, decision Decision, now time.Time) int {
	errs := 0
	entries, duplicates, err := r.Config.Render(state.node)
	if err != nil {
		logger.WithError(err).Error("failed to render the silence matchers for the node")
		return 1
	}
	for _, duplicate := range duplicates {
		logger.WithField("duplicate", duplicate).Warn("silence matchers: the later item is the same silence for this node, it is skipped")
	}

	byIdentity := map[string][]ownSilence{}
	for _, s := range active {
		byIdentity[s.identity] = append(byIdentity[s.identity], s)
	}

	for _, entry := range entries {
		silences := byIdentity[entry.Identity]
		delete(byIdentity, entry.Identity)
		entryLogger := logger.WithField("matchers", entry.Identity)

		if len(silences) == 0 {
			if err := r.create(ctx, entryLogger, entry.Matchers, decision.Until, decision.Record); err != nil {
				entryLogger.WithError(err).Error("failed to create silence")
				errs++
			}
			continue
		}

		// Two own silences for the same (node, entry): keep the latest end, expire the rest
		sort.Slice(silences, func(i, j int) bool { return silences[i].endsAt.After(silences[j].endsAt) })
		for _, duplicate := range silences[1:] {
			entryLogger.WithFields(duplicate.fields()).Info("expiring a duplicate silence")
			if err := r.expire(ctx, duplicate.id); err != nil {
				entryLogger.WithError(err).WithFields(duplicate.fields()).Error("failed to expire silence")
				errs++
			}
		}

		kept := silences[0]
		endsAt := kept.endsAt
		if kept.endsAt.Sub(now) < r.Timing.Lease/2 && decision.Until.After(kept.endsAt) {
			endsAt = decision.Until
		} else if kept.record.Comment() == decision.Record.Comment() {
			continue
		}
		if err := r.update(ctx, entryLogger, kept, endsAt, decision.Record); err != nil {
			entryLogger.WithError(err).WithFields(kept.fields()).Error("failed to extend silence")
			errs++
		}
	}

	// Own silences whose matcher set is no longer configured
	for _, silences := range byIdentity {
		for _, s := range silences {
			logger.WithFields(s.fields()).WithField("rule", RuleNotConfigured).Info("expiring a silence no longer configured")
			if err := r.expire(ctx, s.id); err != nil {
				logger.WithError(err).WithFields(s.fields()).Error("failed to expire silence")
				errs++
			}
		}
	}
	return errs
}

func (r *Reconciler) markDoneAndExpire(ctx context.Context, logger *log.Entry, s ownSilence, record Record) int {
	errs := 0
	// Rewrite the record with done first: expired silences stay readable, and keep the lock
	// from being silenced again during kured's lock release delay (D1 rule 1)
	if _, err := r.post(ctx, s.id, s.startsAt, s.matchers, s.endsAt, record); err != nil {
		logger.WithError(err).WithFields(s.fields()).Error("failed to record done in silence, expiring it anyway")
		errs++
	}
	if err := r.expire(ctx, s.id); err != nil {
		logger.WithError(err).WithFields(s.fields()).Error("failed to expire silence")
		return errs + 1
	}
	logger.WithFields(s.fields()).Info("silence expired")
	return errs
}

func (r *Reconciler) create(ctx context.Context, logger *log.Entry, matchers []*models.Matcher, until time.Time, record Record) error {
	now := strfmt.DateTime(r.Now())
	id, err := r.post(ctx, "", &now, matchers, until, record)
	if err != nil {
		return err
	}
	logger.WithFields(log.Fields{"silence": id, "until": until}).Info("silence created")
	return nil
}

// update extends a silence in place: the same ID, the startsAt Alertmanager returned and the same
// matchers, which Alertmanager requires to update instead of replacing it. A 404 (Alertmanager
// lost the silence, or an HA replica has not received it yet) creates a new one.
func (r *Reconciler) update(ctx context.Context, logger *log.Entry, s ownSilence, until time.Time, record Record) error {
	id, err := r.post(ctx, s.id, s.startsAt, s.matchers, until, record)
	var notFound *silence.PostSilencesNotFound
	if errors.As(err, &notFound) {
		logger.WithFields(s.fields()).Warn("silence not found in Alertmanager, creating a new one")
		return r.create(ctx, logger, s.matchers, until, record)
	}
	if err != nil {
		return err
	}
	if id != s.id {
		logger.WithFields(s.fields()).WithField("newSilence", id).Warn("Alertmanager replaced the silence instead of updating it")
	}
	if until.Equal(s.endsAt) {
		logger.WithFields(s.fields()).Debug("silence record updated")
	} else {
		logger.WithFields(s.fields()).WithField("until", until).Info("silence extended")
	}
	return nil
}

func (r *Reconciler) post(ctx context.Context, id string, startsAt *strfmt.DateTime, matchers []*models.Matcher, until time.Time, record Record) (string, error) {
	endsAt := strfmt.DateTime(until)
	callCtx, cancel := r.callContext(ctx)
	defer cancel()
	params := silence.NewPostSilencesParamsWithContext(callCtx).WithSilence(&models.PostableSilence{
		ID: id,
		Silence: models.Silence{
			Matchers:  matchers,
			StartsAt:  startsAt,
			EndsAt:    &endsAt,
			CreatedBy: ptr.String(CreatedBy),
			Comment:   ptr.String(record.Comment()),
		},
	})
	resp, err := r.Alertmanager.Silence.PostSilences(params)
	if err != nil {
		return "", err
	}
	return resp.Payload.SilenceID, nil
}

func (r *Reconciler) expire(ctx context.Context, id string) error {
	callCtx, cancel := r.callContext(ctx)
	defer cancel()
	_, err := r.Alertmanager.Silence.DeleteSilence(silence.NewDeleteSilenceParamsWithContext(callCtx).WithSilenceID(strfmt.UUID(id)))
	var notFound *silence.DeleteSilenceNotFound
	if errors.As(err, &notFound) {
		return nil
	}
	return err
}

// listOwnSilences lists the silences this tool created, active and expired, with a readable
// record. Silences from 0.0.11 (no record) are skipped and left to run out; active ones with an
// unreadable record are returned apart, to be expired. Silences of others are never touched.
func (r *Reconciler) listOwnSilences(ctx context.Context) ([]ownSilence, []ownSilence, error) {
	callCtx, cancel := r.callContext(ctx)
	defer cancel()
	resp, err := r.Alertmanager.Silence.GetSilences(silence.NewGetSilencesParamsWithContext(callCtx))
	if err != nil {
		return nil, nil, err
	}

	own := []ownSilence{}
	unreadable := []ownSilence{}
	for _, s := range resp.Payload {
		if s == nil || s.ID == nil || s.CreatedBy == nil || *s.CreatedBy != CreatedBy || s.EndsAt == nil {
			continue
		}

		state := ""
		if s.Status != nil && s.Status.State != nil {
			state = *s.Status.State
		}
		silence := ownSilence{
			id:       *s.ID,
			startsAt: s.StartsAt,
			endsAt:   time.Time(*s.EndsAt),
			matchers: s.Matchers,
			identity: Identity(s.Matchers),
			active:   state != models.SilenceStatusStateExpired,
		}

		comment := ""
		if s.Comment != nil {
			comment = *s.Comment
		}
		record, err := ParseRecord(comment)
		switch {
		case errors.Is(err, errNoRecord):
			log.WithField("silence", silence.id).Trace("silence from a previous version, left to run out")
		case err != nil:
			unreadable = append(unreadable, silence)
		default:
			silence.record = record
			own = append(own, silence)
		}
	}
	return own, unreadable, nil
}

// errNodeForbidden wraps a forbidden error from reading a node
type errNodeForbidden struct{ err error }

func (e errNodeForbidden) Error() string { return e.err.Error() }
func (e errNodeForbidden) Unwrap() error { return e.err }

// NodeForbidden marks an error as "no permission to read the node" for the degraded mode (D8)
func NodeForbidden(err error) error { return errNodeForbidden{err: err} }

// IsNodeForbidden reports whether a NodeGetter error is a missing permission
func IsNodeForbidden(err error) bool {
	var forbidden errNodeForbidden
	return errors.As(err, &forbidden)
}
