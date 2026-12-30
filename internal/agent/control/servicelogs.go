package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

// ServiceLogQuestion asks for the end of the log of a swarm service. Somebody waits for the answer.
type ServiceLogQuestion struct {
	ID      string
	Service string
	Task    *string
	Limit   int
}

// ServiceLogAnswer is the agent's answer to a ServiceLogQuestion.
type ServiceLogAnswer struct {
	Tasks   []ServiceLogTask `json:"tasks"`
	Lines   []ServiceLogLine `json:"lines"`
	Problem *string          `json:"problem"`
}

// ServiceLogTask is one queried task of a service.
type ServiceLogTask struct {
	ID      string  `json:"id"`
	Slot    int32   `json:"slot"`
	NodeID  *string `json:"nodeId"`
	State   string  `json:"state"`
	Problem *string `json:"problem"`
}

// ServiceLogLine is one line of a task's output.
type ServiceLogLine struct {
	At     time.Time `json:"at"`
	Task   string    `json:"task"`
	Slot   int32     `json:"slot"`
	NodeID *string   `json:"nodeId"`
	Stream string    `json:"stream"` // stdout or stderr
	Text   string    `json:"text"`
}

var taskIDForm = regexp.MustCompile(`^[0-9a-zA-Z]{1,64}$`)

// serviceLogQuestions reads those of a wanted list. One that is not wholly right is left out: whoever asked gets no answer, and the services do not wait for it.
func serviceLogQuestions(raw json.RawMessage) (all []ServiceLogQuestion) {
	var list []struct {
		ID      string  `json:"id"`
		Service string  `json:"service"`
		Task    *string `json:"task"`
		Limit   int     `json:"limit"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &list) != nil {
		return nil
	}
	for _, one := range list {
		if !idForm.MatchString(one.ID) || !uuidForm.MatchString(one.Service) || one.Limit < 1 || one.Limit > 200 {
			continue
		}
		if one.Task != nil && !taskIDForm.MatchString(*one.Task) {
			continue
		}
		all = append(all, ServiceLogQuestion{ID: one.ID, Service: one.Service, Task: one.Task, Limit: one.Limit})
	}
	return all[:min(len(all), maxQuestions)]
}

// PutServiceLogs answers a ServiceLogQuestion. The refusal is a 404 when nobody waits for it any more.
func (c *Client) PutServiceLogs(ctx context.Context, question string, a ServiceLogAnswer) error {
	a.Tasks, a.Lines = list(a.Tasks), list(a.Lines)
	raw, err := json.Marshal(a)
	if err != nil {
		return errors.New("the service logs cannot be written")
	}
	if len(raw) > MaxLogAnswer {
		return ErrTooLarge
	}
	body := func(time.Time) ([]byte, error) { return raw, nil }
	_, _, err = c.signed(ctx, http.MethodPut, "/nodes/api/agent/service-logs/"+url.PathEscape(question), body, http.Header{"Content-Type": {"application/json"}}, 0, http.StatusNoContent)
	return err
}
