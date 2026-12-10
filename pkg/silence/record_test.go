package silence

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordRoundTrip(t *testing.T) {
	recoveredAt := time.Date(2026, time.March, 2, 10, 20, 0, 123456789, time.UTC)
	records := []Record{
		{Node: "node1", LockCreated: time.Date(2026, time.March, 2, 10, 0, 0, 441623522, time.UTC), BootID: "boot-1"},
		{
			Node: "node2", LockCreated: time.Date(2026, time.March, 2, 10, 0, 0, 0, time.UTC), BootID: "",
			RecoveredAt: &recoveredAt, Done: true, SeenCordoned: true, CordonedBeforeLock: true,
		},
	}

	for _, record := range records {
		comment := record.Comment()
		lines := strings.Split(comment, "\n")
		require.Len(t, lines, 2, "a human line, then the record on one line")
		assert.Contains(t, lines[0], record.Node)

		parsed, err := ParseRecord(comment)
		require.NoError(t, err)
		assert.Equal(t, record.Node, parsed.Node)
		assert.True(t, record.LockCreated.Equal(parsed.LockCreated))
		assert.Equal(t, record.key(), parsed.key())
		assert.Equal(t, record.BootID, parsed.BootID)
		assert.Equal(t, record.Done, parsed.Done)
		assert.Equal(t, record.SeenCordoned, parsed.SeenCordoned)
		assert.Equal(t, record.CordonedBeforeLock, parsed.CordonedBeforeLock)
		if record.RecoveredAt == nil {
			assert.Nil(t, parsed.RecoveredAt)
		} else {
			require.NotNil(t, parsed.RecoveredAt)
			assert.True(t, record.RecoveredAt.Equal(*parsed.RecoveredAt))
		}
		assert.Equal(t, comment, parsed.Comment(), "a parsed record renders the same comment")
	}
}

func TestRecordCarriesTheADRFields(t *testing.T) {
	comment := Record{Node: "node1", LockCreated: lockCreated}.Comment()
	record := comment[strings.LastIndex(comment, "\n")+1:]
	for _, field := range []string{`"node":`, `"lockCreated":`, `"bootID":`, `"recoveredAt":null`, `"done":false`} {
		assert.Contains(t, record, field)
	}
}

func TestParseRecord(t *testing.T) {
	tests := []struct {
		name       string
		comment    string
		noRecord   bool
		unreadable bool
	}{
		{name: "0.0.11 comment: no record", comment: "Silencing during node reboot: node1", noRecord: true},
		{name: "empty comment: no record", comment: "", noRecord: true},
		{name: "broken JSON: unreadable", comment: "Silenced\n{\"node\":", unreadable: true},
		{name: "no node: unreadable", comment: "Silenced\n{\"lockCreated\":\"2026-03-02T10:00:00Z\"}", unreadable: true},
		{name: "no lockCreated: unreadable", comment: "Silenced\n{\"node\":\"node1\"}", unreadable: true},
		{name: "record only, trailing newline", comment: "{\"node\":\"node1\",\"lockCreated\":\"2026-03-02T10:00:00Z\",\"done\":true}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseRecord(tt.comment)
			switch {
			case tt.noRecord:
				assert.ErrorIs(t, err, errNoRecord)
			case tt.unreadable:
				assert.Error(t, err)
				assert.NotErrorIs(t, err, errNoRecord)
			default:
				assert.NoError(t, err)
			}
		})
	}
}

func TestMergeRecords(t *testing.T) {
	assert.Nil(t, mergeRecords(nil))

	early := at(20 * time.Minute)
	late := at(21 * time.Minute)
	merged := mergeRecords([]Record{
		{Node: "node1", LockCreated: lockCreated, BootID: "", RecoveredAt: &late},
		{Node: "node1", LockCreated: lockCreated, BootID: "boot-1", SeenCordoned: true},
		{Node: "node1", LockCreated: lockCreated, RecoveredAt: &early, Done: true},
	})

	require.NotNil(t, merged)
	assert.Equal(t, "boot-1", merged.BootID)
	assert.True(t, merged.SeenCordoned)
	assert.True(t, merged.Done)
	assert.Equal(t, early, *merged.RecoveredAt)
	assert.Equal(t, at(21*time.Minute), late, "inputs are not changed")
}
