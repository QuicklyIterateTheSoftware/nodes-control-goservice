package containers

import "time"

// The outcomes of a deployment. Everything but OutcomePending is final.
const (
	OutcomePending    = "pending"
	OutcomeHealthy    = "healthy"
	OutcomeRolledBack = "rolled-back" // the version before runs
	OutcomeFailed     = "failed"
	OutcomeSuperseded = "superseded" // a newer request came first, so a SwarmService has that one: GET /nodes/api/services/{id}/results has this
)

// SwarmService is a service of a swarm as the stream has it. GET /nodes/api/services/{id} has the rest.
type SwarmService struct {
	ID          string  `json:"id"`
	Consumer    string  `json:"consumer"`
	Swarm       string  `json:"swarm"`
	Name        *string `json:"name"`        // nil until a takeover is done
	Application *string `json:"application"` // of one that was taken over
	// Generation rises with each request that changes something, each restart and each change of the replicas.
	Generation int64  `json:"generation"`
	Wanted     string `json:"wanted"` // running, ended or released, which is handed back
	// State is waiting, pulling, updating, rolling-back, running, degraded, stopped, gone, ending or swarm-away. There can be more.
	State      string    `json:"state"`
	LastState  *string   `json:"lastState"` // with swarm-away: the one before
	StateSince time.Time `json:"stateSince"`
	Problem    *string   `json:"problem"` // what is wrong now. Why a generation failed is in Result
	Image      *string   `json:"image"`   // of the last definition
	Replicas   *int      `json:"replicas"`
	Running    *int      `json:"running"` // nil until its manager has said something of this generation
	Result     *Result   `json:"result"`
}

// Done reports whether the deployment with this word is decided. false too while the row is still that of another one.
func (s SwarmService) Done(deployment string) bool {
	return s.Result != nil && s.Result.Deployment != nil && *s.Result.Deployment == deployment && s.Result.Outcome != OutcomePending
}

// Result is what became of the present generation of a swarm service.
type Result struct {
	Generation int64   `json:"generation"`
	Operation  string  `json:"operation"`  // deploy, restart, scale or takeover
	Deployment *string `json:"deployment"` // the caller's word for it
	Outcome    string  `json:"outcome"`
	Kept       bool    `json:"kept"`    // the tasks of the version before run on, as nothing but volatile values differs
	Reason     *string `json:"reason"`  // for programs, as image-missing or unhealthy
	Problem    *string `json:"problem"` // for people
	// FailedTasks are the last ones, up to 3, the newest first.
	FailedTasks []FailedTask `json:"failedTasks"`
	ImageDigest *string      `json:"imageDigest"`
	RequestedAt time.Time    `json:"requestedAt"`
	RequestedBy string       `json:"requestedBy"`
	At          *time.Time   `json:"at"` // when it was decided
	// HealthySince is since when all tasks run this version and are healthy, also while the outcome is pending because Swarm still
	// watches them. Nil: they are not, or that is not known.
	HealthySince *time.Time `json:"healthySince"`
	ImageLocal   *bool      `json:"imageLocal"`
	ReturnsTo    *int64     `json:"returnsTo"` // the generation whose definition this one brings back
}

// FailedTask is a task that failed. The end of its output is in GET /nodes/api/services/{id}.
type FailedTask struct {
	ID       string    `json:"id"`
	Node     *TaskNode `json:"node"`
	State    string    `json:"state"`
	Error    *string   `json:"error"`
	ExitCode *int      `json:"exitCode"`
}

// TaskNode is the machine of a task.
type TaskNode struct {
	ID       string  `json:"id"` // in its swarm
	Hostname *string `json:"hostname"`
	Target   *string `json:"target"` // its name in qits-system
}
