package silence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"text/template"

	"github.com/prometheus/alertmanager/api/v2/models"
	log "github.com/sirupsen/logrus"
)

// validationNodeName is the node name the matchers are rendered with at startup, to validate them
const validationNodeName = "validation-node"

// Entry is one configured silence: its matchers, ANDed by Alertmanager, rendered for one node
type Entry struct {
	// Matchers as configured, in the configured order
	Matchers []*models.Matcher
	// Identity is the normalised matcher set, see Identity
	Identity string
}

// Config is the parsed --silence-matchers-json. Each item of the JSON list is one silence:
// either a matcher object (a silence on that one matcher) or a list of matcher objects (one
// silence on all of them). Values are Go templates rendered with {{.NodeName}}.
type Config struct {
	tmpl *template.Template
}

// ParseConfig parses and validates --silence-matchers-json. The matchers are rendered once with a
// placeholder node name, so a misspelt template key, a malformed item or a silence Alertmanager
// would reject fails at startup instead of at the first reboot. Two items that are the same
// silence whatever the node are rejected too.
func ParseConfig(matchersJSON string) (*Config, error) {
	tmpl, err := template.New("matchers").Option("missingkey=error").Parse(matchersJSON)
	if err != nil {
		return nil, err
	}

	config := &Config{tmpl: tmpl}
	entries, duplicates, err := config.Render(validationNodeName)
	if err != nil {
		return nil, err
	}
	if len(duplicates) > 0 {
		return nil, fmt.Errorf("silence matchers: %s", duplicates[0])
	}
	for _, entry := range entries {
		for _, matcher := range entry.Matchers {
			if !legacyLabelName.MatchString(*matcher.Name) {
				log.WithField("name", *matcher.Name).Warn(
					"matcher name is not a classic label name: an Alertmanager running with --enable-feature=classic-mode rejects it")
			}
		}
	}
	return config, nil
}

// Render renders the configured entries for one node and validates them. Two items can render to
// the same silence for one node only (a node-scoped item and an item naming that node): the later
// one is dropped, and described in duplicates, so the node still gets its silences.
func (c *Config) Render(nodeName string) (entries []Entry, duplicates []string, err error) {
	var rendered bytes.Buffer
	if err := c.tmpl.Execute(&rendered, map[string]string{"NodeName": nodeName}); err != nil {
		return nil, nil, err
	}
	return parseEntries(rendered.Bytes())
}

func parseEntries(data []byte) ([]Entry, []string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, nil, fmt.Errorf("silence matchers must be a JSON list: %w", err)
	}
	if len(items) == 0 {
		return nil, nil, errors.New("silence matchers: the list is empty, nothing would be silenced")
	}

	entries := make([]Entry, 0, len(items))
	duplicates := []string{}
	seen := map[string]int{}
	for i, item := range items {
		matchers, err := parseItem(item)
		if err != nil {
			return nil, nil, fmt.Errorf("silence matchers item %d: %w", i, err)
		}
		if err := validateSilenceMatchers(matchers); err != nil {
			return nil, nil, fmt.Errorf("silence matchers item %d: %w", i, err)
		}

		identity := Identity(matchers)
		if previous, ok := seen[identity]; ok {
			duplicates = append(duplicates, fmt.Sprintf("items %d and %d are the same silence %s", previous, i, identity))
			continue
		}
		seen[identity] = i

		entries = append(entries, Entry{Matchers: matchers, Identity: identity})
	}
	return entries, duplicates, nil
}

// parseItem parses one item: a matcher object, or a non-empty list of matcher objects
func parseItem(item json.RawMessage) ([]*models.Matcher, error) {
	item = bytes.TrimSpace(item)
	switch {
	case len(item) > 0 && item[0] == '{':
		matcher, err := parseMatcher(item)
		if err != nil {
			return nil, err
		}
		return []*models.Matcher{matcher}, nil

	case len(item) > 0 && item[0] == '[':
		var elements []json.RawMessage
		if err := json.Unmarshal(item, &elements); err != nil {
			return nil, err
		}
		if len(elements) == 0 {
			return nil, errors.New("a list of matchers must not be empty")
		}
		matchers := make([]*models.Matcher, 0, len(elements))
		for j, element := range elements {
			element = bytes.TrimSpace(element)
			if len(element) == 0 || element[0] != '{' {
				return nil, fmt.Errorf("matcher %d: must be an object, got %s", j, element)
			}
			matcher, err := parseMatcher(element)
			if err != nil {
				return nil, fmt.Errorf("matcher %d: %w", j, err)
			}
			matchers = append(matchers, matcher)
		}
		return matchers, nil

	default:
		return nil, fmt.Errorf("must be a matcher object or a list of matcher objects, got %s", item)
	}
}

// legacyLabelName is the classic Prometheus label name. Alertmanager enforces it only in classic
// mode; by default it accepts any non-empty UTF-8 name, which a JSON string always is.
var legacyLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func parseMatcher(data json.RawMessage) (*models.Matcher, error) {
	matcher := &models.Matcher{}
	if err := json.Unmarshal(data, matcher); err != nil {
		return nil, err
	}
	if matcher.Name == nil || matcher.Value == nil || matcher.IsRegex == nil {
		return nil, fmt.Errorf("matcher is missing required fields (name, value, isRegex): %s", data)
	}
	if *matcher.Name == "" {
		return nil, fmt.Errorf("matcher has an empty name: %s", data)
	}
	return matcher, nil
}

func isEqual(matcher *models.Matcher) bool {
	return matcher.IsEqual == nil || *matcher.IsEqual
}

// matchesEmpty reports whether a matcher matches a missing label (the empty string). Regexes are
// anchored, as in Alertmanager.
func matchesEmpty(matcher *models.Matcher) (bool, error) {
	matches := *matcher.Value == ""
	if *matcher.IsRegex {
		re, err := regexp.Compile("^(?:" + *matcher.Value + ")$")
		if err != nil {
			return false, fmt.Errorf("matcher %s: invalid regex: %w", *matcher.Name, err)
		}
		matches = re.MatchString("")
	}
	if !isEqual(matcher) {
		matches = !matches
	}
	return matches, nil
}

// validateSilenceMatchers rejects what Alertmanager rejects: an invalid regex, and a silence whose
// every matcher matches the empty string (it would silence every alert)
func validateSilenceMatchers(matchers []*models.Matcher) error {
	allMatchEmpty := true
	for _, matcher := range matchers {
		matches, err := matchesEmpty(matcher)
		if err != nil {
			return err
		}
		if !matches {
			allMatchEmpty = false
		}
	}
	if allMatchEmpty {
		return errors.New("every matcher matches the empty string, Alertmanager rejects such a silence")
	}
	return nil
}

type normalisedMatcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual bool   `json:"isEqual"`
}

// Identity normalises a matcher set into a comparable string: each matcher as
// (name, value, isRegex, isEqual), a missing isEqual read as true, sorted, duplicates dropped.
// Alertmanager keeps the posted order and always returns isEqual, so the configured and the
// returned matchers of the same silence differ until normalised.
func Identity(matchers []*models.Matcher) string {
	normalised := make([]normalisedMatcher, 0, len(matchers))
	for _, matcher := range matchers {
		n := normalisedMatcher{IsEqual: isEqual(matcher)}
		if matcher.Name != nil {
			n.Name = *matcher.Name
		}
		if matcher.Value != nil {
			n.Value = *matcher.Value
		}
		if matcher.IsRegex != nil {
			n.IsRegex = *matcher.IsRegex
		}
		normalised = append(normalised, n)
	}

	sort.Slice(normalised, func(i, j int) bool {
		a, b := normalised[i], normalised[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Value != b.Value {
			return a.Value < b.Value
		}
		if a.IsRegex != b.IsRegex {
			return !a.IsRegex
		}
		return !a.IsEqual && b.IsEqual
	})

	deduplicated := normalised[:0]
	for i, n := range normalised {
		if i == 0 || n != normalised[i-1] {
			deduplicated = append(deduplicated, n)
		}
	}

	identity, _ := json.Marshal(deduplicated)
	return string(identity)
}
