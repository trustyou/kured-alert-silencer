package silence

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CreatedBy marks the silences this tool owns
const CreatedBy = "kured-alert-silencer"

// Record is the state of one lock (node, lockCreated), kept as the last line of the comment of
// each of its silences. Read back from active and expired silences, it lets the silencer restart
// without losing track of a reboot, and keeps silences from coming back once a lock is done.
type Record struct {
	Node        string     `json:"node"`
	LockCreated time.Time  `json:"lockCreated"`
	BootID      string     `json:"bootID"`
	RecoveredAt *time.Time `json:"recoveredAt"`
	Done        bool       `json:"done"`
	// SeenCordoned is true once the node was seen unschedulable during the lock (D1 rule 6)
	SeenCordoned bool `json:"seenCordoned,omitempty"`
	// CordonedBeforeLock copies the lock metadata: the node was cordoned before kured took the
	// lock, so kured leaves it cordoned after the reboot (D1 rule 4, also after the lock is gone)
	CordonedBeforeLock bool `json:"cordonedBeforeLock,omitempty"`
	// CordonedAfterReboot is true once the node was seen Ready but still unschedulable after its
	// reboot: kured uncordoned it later than it became Ready, so recovery starts at the first pass
	// that sees it uncordoned (D1 rule 4)
	CordonedAfterReboot bool `json:"cordonedAfterReboot,omitempty"`
}

// recordKey identifies one lock: (node, lockCreated)
type recordKey struct {
	node        string
	lockCreated string
}

func keyOf(node string, lockCreated time.Time) recordKey {
	return recordKey{node: node, lockCreated: lockCreated.UTC().Format(time.RFC3339Nano)}
}

func (r Record) key() recordKey {
	return keyOf(r.Node, r.LockCreated)
}

// Comment renders the silence comment: a human readable line, then the record as one JSON line
func (r Record) Comment() string {
	record, _ := json.Marshal(r)
	return fmt.Sprintf("Silenced by %s while kured reboots node %s\n%s", CreatedBy, r.Node, record)
}

var errNoRecord = errors.New("comment carries no record")

// ParseRecord reads the record from the last line of a silence comment. It returns errNoRecord
// when the last line is not JSON at all (a silence made by 0.0.11, left alone), and another
// error when it looks like a record but cannot be read (expired, fails toward paging).
func ParseRecord(comment string) (Record, error) {
	lines := strings.Split(strings.TrimSpace(comment), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if !strings.HasPrefix(last, "{") {
		return Record{}, errNoRecord
	}

	var record Record
	if err := json.Unmarshal([]byte(last), &record); err != nil {
		return Record{}, fmt.Errorf("unreadable record: %w", err)
	}
	if record.Node == "" || record.LockCreated.IsZero() {
		return Record{}, fmt.Errorf("unreadable record: node or lockCreated missing in %s", last)
	}
	return record, nil
}

// mergeRecords combines the records of the silences of one lock: each entry is written on its
// own, so one failed write can leave them apart. A flag set on any of them stands, the earliest
// recoveredAt wins, and a known bootID wins over an unknown one.
func mergeRecords(records []Record) *Record {
	if len(records) == 0 {
		return nil
	}

	merged := records[0]
	if merged.RecoveredAt != nil {
		recoveredAt := *merged.RecoveredAt
		merged.RecoveredAt = &recoveredAt
	}
	for _, record := range records[1:] {
		merged.Done = merged.Done || record.Done
		merged.SeenCordoned = merged.SeenCordoned || record.SeenCordoned
		merged.CordonedBeforeLock = merged.CordonedBeforeLock || record.CordonedBeforeLock
		merged.CordonedAfterReboot = merged.CordonedAfterReboot || record.CordonedAfterReboot
		if merged.BootID == "" {
			merged.BootID = record.BootID
		}
		if record.RecoveredAt != nil && (merged.RecoveredAt == nil || record.RecoveredAt.Before(*merged.RecoveredAt)) {
			recoveredAt := *record.RecoveredAt
			merged.RecoveredAt = &recoveredAt
		}
	}
	return &merged
}
