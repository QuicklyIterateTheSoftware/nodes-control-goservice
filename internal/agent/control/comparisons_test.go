package control

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestQuestionsAboutDefinitions(t *testing.T) {
	const id, service = "0d000000-0000-4000-8000-000000000001", "0e100000-0000-4000-8000-000000000001"
	good := `{"id":"` + id + `","service":{"id":"` + service + `","generation":1,"operation":"deploy","wanted":"running","consumer":"a","name":"dev-a","replicas":1,
		"definition":{"consumer":"a","name":"dev-a","image":"a:1","replicas":1}}}`
	list := func(more string) string {
		return fmt.Sprintf(`{"version":1,"revision":1,"network":{"id":"%s","name":"n"},"containers":[],"services":[],"removals":[],"logs":[]%s}`, id, more)
	}
	for name, c := range map[string]struct {
		more string
		want int
	}{
		"none, from an older control service": {"", 0},
		"one":                                 {`,"comparisons":[` + good + `]`, 1},
		"one that is no question":             {`,"comparisons":[{"id":"x"},` + good + `,{"id":"` + id + `","service":{"id":"` + service + `"}}]`, 1},
		"no list":                             {`,"comparisons":{}`, 0},
	} {
		l, err := parseWanted([]byte(list(c.more)), id)
		if err != nil {
			t.Errorf("%s: the services wait for a question: %v", name, err)
			continue
		}
		if len(l.Comparisons) != c.want || c.want > 0 && (l.Comparisons[0].ID != id || l.Comparisons[0].Service.Definition.Image != "a:1") {
			t.Errorf("%s: %+v", name, l.Comparisons)
		}
	}
}

func TestAnAgentSaysWhatItCanDo(t *testing.T) {
	raw, err := json.Marshal((&ReportedSwarm{ID: "a"}).whole())
	var body struct{ Abilities []string }
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil || len(body.Abilities) != 7 {
		t.Errorf("%s, %v", raw, err)
	}
}

func TestQuestionsAboutServiceLogs(t *testing.T) {
	const id, service = "0d000000-0000-4000-8000-000000000001", "0e100000-0000-4000-8000-000000000001"
	good := `{"id":"` + id + `","service":"` + service + `","task":"t1k9m3c7r5b8n4d6f0ghw2x5y","limit":100}`
	list := func(more string) string {
		return fmt.Sprintf(`{"version":1,"revision":1,"network":{"id":"%s","name":"n"},"containers":[],"services":[],"removals":[],"logs":[]%s}`, id, more)
	}
	for name, c := range map[string]struct {
		more string
		want int
	}{
		"none, from an older control service": {"", 0},
		"one":                                 {`,"serviceLogs":[` + good + `]`, 1},
		"one with bad entries skipped":        {`,"serviceLogs":[{"id":"x"},` + good + `,{"id":"` + id + `","service":"` + service + `","task":"bad/id","limit":50},{"id":"` + id + `","service":"` + service + `","limit":201}]`, 1},
		"no list":                             {`,"serviceLogs":{}`, 0},
	} {
		l, err := parseWanted([]byte(list(c.more)), id)
		if err != nil {
			t.Errorf("%s: the services wait for a question: %v", name, err)
			continue
		}
		if len(l.ServiceLogs) != c.want || c.want > 0 && (l.ServiceLogs[0].ID != id || l.ServiceLogs[0].Service != service || l.ServiceLogs[0].Limit != 100 || l.ServiceLogs[0].Task == nil || *l.ServiceLogs[0].Task != "t1k9m3c7r5b8n4d6f0ghw2x5y") {
			t.Errorf("%s: %+v", name, l.ServiceLogs)
		}
	}
}
