package silence

import (
	"testing"

	"github.com/aws/smithy-go/ptr"
	"github.com/prometheus/alertmanager/api/v2/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func matcher(name, value string, isRegex bool) *models.Matcher {
	return &models.Matcher{Name: ptr.String(name), Value: ptr.String(value), IsRegex: ptr.Bool(isRegex)}
}

func TestParseConfigShapes(t *testing.T) {
	tests := []struct {
		name string
		json string
		// want lists, per entry, the rendered matchers for node1 as name=value
		want [][]string
	}{
		{
			name: "matcher objects (0.0.x format): one silence each",
			json: `[{"name": "instance", "value": "{{.NodeName}}", "isRegex": false}, {"name": "alertname", "value": "node_reboot", "isRegex": false}]`,
			want: [][]string{{"instance=node1"}, {"alertname=node_reboot"}},
		},
		{
			name: "list of matchers: one silence on all of them",
			json: `[[{"name": "alertname", "value": "OSDDown", "isRegex": false}, {"name": "node", "value": "{{.NodeName}}", "isRegex": false}]]`,
			want: [][]string{{"alertname=OSDDown", "node=node1"}},
		},
		{
			name: "both shapes mixed",
			json: `[
				{"name": "node", "value": "{{.NodeName}}", "isRegex": false},
				[{"name": "alertname", "value": "OSDDown", "isRegex": false}, {"name": "node", "value": "{{.NodeName}}", "isRegex": false}],
				{"name": "alertname", "value": "ClusterHealthWarning", "isRegex": false}
			]`,
			want: [][]string{{"node=node1"}, {"alertname=OSDDown", "node=node1"}, {"alertname=ClusterHealthWarning"}},
		},
		{
			name: "regex and negative matchers",
			json: `[[{"name": "alertname", "value": "Kube.*", "isRegex": true}, {"name": "node", "value": "{{.NodeName}}", "isRegex": false, "isEqual": false}]]`,
			want: [][]string{{"alertname=Kube.*", "node=node1"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ParseConfig(tt.json)
			require.NoError(t, err)

			entries, duplicates, err := config.Render("node1")
			require.NoError(t, err)
			assert.Empty(t, duplicates)
			require.Len(t, entries, len(tt.want))
			for i, entry := range entries {
				got := []string{}
				for _, m := range entry.Matchers {
					got = append(got, *m.Name+"="+*m.Value)
				}
				assert.Equal(t, tt.want[i], got)
				assert.Equal(t, Identity(entry.Matchers), entry.Identity)
			}
		})
	}
}

func TestParseConfigRejects(t *testing.T) {
	tests := []struct {
		name string
		json string
	}{
		{"not JSON", `[{name: "instance", "value": "{{.NodeName}}", "isRegex": false}]`},
		{"not a list", `{"name": "instance", "value": "{{.NodeName}}", "isRegex": false}`},
		{"empty list", `[]`},
		{"null item", `[null]`},
		{"scalar item", `["instance"]`},
		{"number item", `[42]`},
		{"empty list item", `[[]]`},
		{"nested list", `[[[{"name": "instance", "value": "x", "isRegex": false}]]]`},
		{"null in a list item", `[[{"name": "instance", "value": "x", "isRegex": false}, null]]`},
		{"scalar in a list item", `[[{"name": "instance", "value": "x", "isRegex": false}, "x"]]`},
		{"missing isRegex", `[{"name": "instance", "value": "{{.NodeName}}"}]`},
		{"missing value", `[{"name": "instance", "isRegex": false}]`},
		{"missing name", `[{"value": "x", "isRegex": false}]`},
		{"missing field in a list item", `[[{"name": "alertname", "value": "X", "isRegex": false}, {"name": "node", "value": "{{.NodeName}}"}]]`},
		{"empty name", `[{"name": "", "value": "x", "isRegex": false}]`},
		{"invalid regex", `[{"name": "alertname", "value": "(", "isRegex": true}]`},
		{"matches the empty string: empty value", `[{"name": "alertname", "value": "", "isRegex": false}]`},
		{"matches the empty string: regex .*", `[{"name": "alertname", "value": ".*", "isRegex": true}]`},
		{"matches the empty string: negative matcher", `[{"name": "alertname", "value": "X", "isRegex": false, "isEqual": false}]`},
		{"every matcher of a list matches the empty string", `[[{"name": "a", "value": "", "isRegex": false}, {"name": "b", "value": ".*", "isRegex": true}]]`},
		{"same silence twice: object and list", `[{"name": "node", "value": "{{.NodeName}}", "isRegex": false}, [{"name": "node", "value": "{{.NodeName}}", "isRegex": false}]]`},
		{"same silence twice: order differs", `[[{"name": "a", "value": "1", "isRegex": false}, {"name": "b", "value": "2", "isRegex": false}], [{"name": "b", "value": "2", "isRegex": false}, {"name": "a", "value": "1", "isRegex": false}]]`},
		{"same silence twice: isEqual omitted and true", `[{"name": "a", "value": "1", "isRegex": false}, {"name": "a", "value": "1", "isRegex": false, "isEqual": true}]`},
		{"misspelt template key", `[{"name": "node", "value": "{{.Nodename}}", "isRegex": false}]`},
		{"broken template", `[{"name": "node", "value": "{{.NodeName", "isRegex": false}]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseConfig(tt.json)
			assert.Error(t, err)
		})
	}
}

func TestParseConfigAcceptsAMatcherNotMatchingEmpty(t *testing.T) {
	// a negative matcher matches a missing label, but the silence has another matcher that does not
	_, err := ParseConfig(`[[{"name": "alertname", "value": "X", "isRegex": false}, {"name": "node", "value": "{{.NodeName}}", "isRegex": false, "isEqual": false}]]`)
	assert.NoError(t, err)
}

func TestRenderDropsASilenceDuplicatedForOneNode(t *testing.T) {
	config, err := ParseConfig(`[
		{"name": "node", "value": "{{.NodeName}}", "isRegex": false},
		{"name": "node", "value": "worker-1", "isRegex": false},
		{"name": "alertname", "value": "OSDDown", "isRegex": false}
	]`)
	require.NoError(t, err, "the items differ for every node but one")

	entries, duplicates, err := config.Render("worker-1")
	require.NoError(t, err)
	assert.Len(t, duplicates, 1)
	require.Len(t, entries, 2, "the duplicate is dropped, the rest kept")
	assert.Equal(t, "worker-1", *entries[0].Matchers[0].Value)
	assert.Equal(t, "OSDDown", *entries[1].Matchers[0].Value)

	entries, duplicates, err = config.Render("worker-2")
	require.NoError(t, err)
	assert.Empty(t, duplicates)
	assert.Len(t, entries, 3)
}

func TestParseConfigAcceptsAnyNonEmptyLabelName(t *testing.T) {
	// Alertmanager accepts UTF-8 label names by default; only classic mode rejects them, so
	// they are warned about, not rejected
	_, err := ParseConfig(`[{"name": "k8s.node.name", "value": "{{.NodeName}}", "isRegex": false}]`)
	assert.NoError(t, err)
	assert.False(t, legacyLabelName.MatchString("k8s.node.name"))
	assert.True(t, legacyLabelName.MatchString("node_name"))
	assert.False(t, legacyLabelName.MatchString("1node"))
}

func TestIdentity(t *testing.T) {
	a := matcher("alertname", "OSDDown", false)
	b := matcher("node", "node1", false)
	bReturned := matcher("node", "node1", false)
	bReturned.IsEqual = ptr.Bool(true)
	bNegative := matcher("node", "node1", false)
	bNegative.IsEqual = ptr.Bool(false)
	bRegex := matcher("node", "node1", true)

	// order and a missing isEqual do not matter: Alertmanager keeps the posted order and fills isEqual
	assert.Equal(t, Identity([]*models.Matcher{a, b}), Identity([]*models.Matcher{bReturned, a}))
	// duplicates are dropped
	assert.Equal(t, Identity([]*models.Matcher{a, b}), Identity([]*models.Matcher{a, b, bReturned}))
	// any field of a matcher matters
	assert.NotEqual(t, Identity([]*models.Matcher{a, b}), Identity([]*models.Matcher{a, bNegative}))
	assert.NotEqual(t, Identity([]*models.Matcher{a, b}), Identity([]*models.Matcher{a, bRegex}))
	assert.NotEqual(t, Identity([]*models.Matcher{a, b}), Identity([]*models.Matcher{a}))
	assert.NotEqual(t, Identity([]*models.Matcher{a, b}), Identity([]*models.Matcher{a, matcher("node", "node2", false)}))
}
