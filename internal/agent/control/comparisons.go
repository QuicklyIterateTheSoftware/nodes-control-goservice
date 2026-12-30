package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

// What this agent can do with services beyond the first version of the contract. The control service asks no agent for what it does not name.
const (
	// AbilityCompare: it answers a ServiceQuestion.
	AbilityCompare = "compare"
	// AbilityImageHere: it deploys a version whose image is on its node while the registry does not give it.
	AbilityImageHere = "image-here"
	// AbilityHealthySince: a result has HealthySince.
	AbilityHealthySince = "healthy-since"
	// AbilityExistingSecret: a secret file without content is told apart from one whose content was lost.
	AbilityExistingSecret = "existing-secret"
	// AbilityLive: it reports ServiceLive, and when a machine of the swarm changed.
	AbilityLive = "live"
	// AbilityServiceDirectories: it creates and mounts managed /srv/<project>/<component>/<name> directories on services.
	AbilityServiceDirectories = "service-directories"
	// AbilityServiceLogs: it answers a ServiceLogQuestion.
	AbilityServiceLogs = "service-logs"
)

// Abilities are all that this agent has.
func Abilities() []string {
	return []string{AbilityCompare, AbilityExistingSecret, AbilityHealthySince, AbilityImageHere, AbilityLive, AbilityServiceDirectories, AbilityServiceLogs}
}

// MaxComparison is the largest answer to a ServiceQuestion that the control service takes, in bytes of JSON.
const MaxComparison = 1 << 20

// ServiceQuestion asks what a definition would change. Somebody waits for the answer.
type ServiceQuestion struct {
	ID string
	// Service has the definition. Its ID is that of the service, or one that nobody has when there is none.
	Service WantedService
}

// ServiceComparison is what a definition would change. It has no value of a field: that could be a secret.
type ServiceComparison struct {
	// Found: Docker has a service of this name.
	Found   bool            `json:"found"`
	Changes []ServiceChange `json:"changes"`
	// ReplacesTasks says that the tasks which run now would be replaced, or ended.
	ReplacesTasks bool `json:"replacesTasks"`
	// Problems are what would let the definition fail, and what is not known, for people.
	Problems []string `json:"problems"`
	// Problem is why there is no comparison.
	Problem *string `json:"problem"`
}

// ServiceChange is a field that would change.
type ServiceChange struct {
	// Field is as in the request, like health.timeoutSeconds. What no request can say begins with docker., and is the path in Docker's specification.
	Field string `json:"field"`
	// Name is that of the variable, the label, the volume's path or whatever has one in this field.
	Name          *string `json:"name"`
	Change        string  `json:"change"` // added, removed or changed
	ReplacesTasks bool    `json:"replacesTasks"`
}

// serviceQuestions reads those of a list. One that is not wholly right is left out: whoever asked gets no answer, and the services do not wait for it.
func serviceQuestions(raw json.RawMessage) (all []ServiceQuestion) {
	var list []struct {
		ID      string          `json:"id"`
		Service json.RawMessage `json:"service"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &list) != nil {
		return nil
	}
	for _, one := range list {
		q := ServiceQuestion{ID: one.ID}
		if !idForm.MatchString(one.ID) || json.Unmarshal(one.Service, &q.Service) != nil || !uuidForm.MatchString(q.Service.ID) || q.Service.Definition == nil || q.Service.check() != nil {
			continue
		}
		all = append(all, q)
	}
	return all[:min(len(all), maxQuestions)]
}

// PutComparison answers a ServiceQuestion. The refusal is a 404 when nobody waits for it any more.
func (c *Client) PutComparison(ctx context.Context, question string, a ServiceComparison) error {
	a.Changes, a.Problems = list(a.Changes), list(a.Problems)
	raw, err := json.Marshal(a)
	if err != nil {
		return errors.New("the comparison cannot be written")
	}
	if len(raw) > MaxComparison {
		return ErrTooLarge
	}
	body := func(time.Time) ([]byte, error) { return raw, nil }
	_, _, err = c.signed(ctx, http.MethodPut, "/nodes/api/agent/service-comparisons/"+url.PathEscape(question), body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusNoContent)
	return err
}
