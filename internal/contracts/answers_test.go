package contracts_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/nodes-control-goservice/docs"
)

// code is a word of a refusal, as the document spells it.
var code = regexp.MustCompile(`\b(?:[a-z]+(?:-[a-z0-9]+)+|unavailable|ended)\b`)

// Consumers build their pacts from the golden masters alone. So each answer the document has is recorded:
// every status of every operation, and every code of a refusal.
// The index names the ids and times in them, which consumers match by their form.
func TestEveryDocumentedAnswerIsRecorded(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string `yaml:"operationId"`
			Security    []any
			Responses   map[string]struct {
				Description string
				Content     map[string]any
			}
		}
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, operations := range spec.Paths {
		for _, o := range operations {
			for status, answer := range o.Responses {
				if _, stream := answer.Content["text/event-stream"]; stream {
					continue // it has no end; golib/containers/testdata has one of its beginning
				}
				if o.OperationID == "openAgentTerminal" && status == "200" {
					continue // bidirectional binary frame stream; tested in unit/e2e and refusal pacts
				}
				if o.OperationID == "streamUse" && status == "101" {
					continue // a WebSocket has no body to record; internal/server/uselive_test.go has its messages. Its refusals are recorded
				}
				name := o.OperationID + " " + status
				codes := slices.DeleteFunc(code.FindAllString(answer.Description, -1), func(c string) bool { return strings.HasPrefix(c, "qits-") })
				if status < "400" || len(codes) == 0 { // the refusals by role have no body
					want = append(want, name)
					continue
				}
				for _, c := range codes {
					want = append(want, name+" "+c)
				}
				if status == "403" && len(o.Security) > 0 { // the one by role comes beside those with a code
					want = append(want, name)
				}
			}
		}
	}

	var index struct {
		States []struct {
			Name       string
			Operations []struct {
				OperationID string
				Status      int
				File        *string
				Frozen      struct{ IDs, Instants []string }
			}
		}
	}
	const dir = "../../golden-masters"
	read := func(name string, out any) {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil {
			err = json.Unmarshal(raw, out)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	read("index.json", &index)
	var got []string
	for _, state := range index.States {
		names := map[string]bool{}
		for _, o := range state.Operations {
			if names[o.OperationID] { // a consumer finds a recording by its state and operation
				t.Errorf("%s: %s is recorded twice", state.Name, o.OperationID)
			}
			names[o.OperationID] = true
			answer := fmt.Sprintf("%s %d", o.OperationID, o.Status)
			if o.File != nil {
				var body any
				read(*o.File, &body)
				if problem, _ := body.(map[string]any); o.Status >= 400 && problem["code"] != nil { // not the gate's 401
					answer += fmt.Sprintf(" %v", problem["code"])
				}
				var ids, instants []string
				leaves("$", body, func(path, text string) {
					if uuid.Validate(text) == nil {
						ids = append(ids, path)
					} else if _, err := time.Parse(time.RFC3339, text); err == nil {
						instants = append(instants, path)
					}
				})
				for _, pair := range [][2][]string{{ids, o.Frozen.IDs}, {instants, o.Frozen.Instants}} {
					if want := sorted(pair[0]); !slices.Equal(want, sorted(pair[1])) {
						t.Errorf("%s, %s: frozen are %q, recorded %q", state.Name, answer, pair[1], want)
					}
				}
			}
			got = append(got, answer)
		}
	}
	want, got = sorted(want), sorted(got)
	diff := func(a, b []string) string {
		return strings.Join(slices.DeleteFunc(slices.Clone(a), func(s string) bool { return slices.Contains(b, s) }), "\n  ")
	}
	if missing := diff(want, got); missing != "" {
		t.Errorf("documented, and not recorded:\n  %s", missing)
	}
	if extra := diff(got, want); extra != "" {
		t.Errorf("recorded, and not documented:\n  %s", extra)
	}
}

func sorted(list []string) []string {
	list = slices.Clone(list)
	slices.Sort(list)
	return slices.Compact(list)
}

// plain is a name that a path has without quotes.
var plain = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// leaves gives each text in v with its path, as the index spells it.
func leaves(path string, v any, each func(path, text string)) {
	switch v := v.(type) {
	case string:
		each(path, v)
	case []any:
		for _, e := range v {
			leaves(path+"[*]", e, each)
		}
	case map[string]any:
		for k, e := range v {
			step := "." + k
			if !plain.MatchString(k) { // a label, say
				step = "['" + k + "']"
			}
			leaves(path+step, e, each)
		}
	}
}
