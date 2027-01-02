// Package server is the HTTP API: /nodes and /join.
package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/docs"
	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

const (
	maxBody = 4 << 10
	maxList = 64 << 10 // the body of a list of ports or addresses
	// maxReport is the body of an agent's report: 253 paths and 32 addresses, with their longest texts.
	maxReport = 512 << 10
	// maxResources is the body of an agent's resources: 128 mount points of 4096 bytes and the numbers, with room.
	maxResources = 1 << 20

	// patience is how long an operation that callers of this platform's network wait for may take, the
	// waits for a database that is away included. qits-dns gives up after 10 s.
	patience = 8 * time.Second
)

// Deps are what the API works with.
type Deps struct {
	Auth   *auth.Validator
	Nodes  *nodes.Nodes
	Limits *Limits
	// Programs are the agent, for new machines; nil has none.
	Programs Programs
	// SigningKeys reads the Ed25519 daemon release-signing public keys from qits-release.
	SigningKeys SigningKeys
	// MgmtCAPEM is the management client CA PEM bundle (QITS_TRUST_ANCHORS) embedded in public-endpoint installers.
	MgmtCAPEM string
	Outside   Outside
	// Hold keeps the public address open while an invitation for a machine outside is made; nil when it always is.
	Hold   func() (release func())
	Probes *health.Registry
	Log    *slog.Logger
	// Environment is the first part of the ids of the platform's clients.
	Environment string
}

// Mux takes the routes: *http.ServeMux, or the recorder of the contract tests.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// New is the whole API.
func New(d Deps) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d)
	return httpx.Middleware(mux)
}

// Register puts every route on mux.
func Register(mux Mux, d Deps) {
	q := http.NewServeMux()
	d.Probes.Register(q)
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	mux.Handle("/nodes/q/", http.StripPrefix("/nodes", q))

	wire := apicall.Options{ContentLength: true} // so that qits-dns sees an answer that was cut short
	signedIn := apicall.Roles(d.Auth.Middleware, map[apicall.Operation][]string{
		apigen.OpListNodes:            readers,
		apigen.OpGetNode:              readers,
		apigen.OpListAgentPins:        readers,
		apigen.OpListNodeResources:    readers,
		apigen.OpStreamUse:            useReaders,
		apigen.OpGetNodeDiskHistory:   readers,
		apigen.OpCreateNode:           writers,
		apigen.OpCreatePublicEndpoint: writers,
		apigen.OpPinPublicEndpoint:    writers,
		apigen.OpPutNodeName:          writers,
		apigen.OpDeleteNode:           writers,
		apigen.OpRemoveNode:           writers,
		apigen.OpRevokeJoinToken:      writers,
		apigen.OpPutPublicAddresses:   writers,
		apigen.OpPutAllowedPorts:      writers,
		apigen.OpPutMemoryLimit:       writers,
		apigen.OpPutUsableMemory:      writers,
		apigen.OpDeleteUsableMemory:   writers,
		apigen.OpPutProxy:             writers,
		apigen.OpCreateJoinToken:      writers,
		apigen.OpListSubnets:          readers,
		apigen.OpListCleanups:         readers,
		apigen.OpGetNodeCleanup:       readers,
		apigen.OpListCleanupRuns:      readers,
		apigen.OpRunCleanup:           writers,
		apigen.OpListMirrors:          readers,
		apigen.OpGetNodeMirror:        readers,
		apigen.OpPutNodeMirror:        writers,
		apigen.OpResetNodeMirror:      writers,
		apigen.OpDeleteMirrorReset:    writers,
		apigen.OpGetBackup:            backupReaders,
		apigen.OpPutNodeBackupStore:   writers,
		apigen.OpPutNodeRestoreTest:   writers,
		apigen.OpListImagePins:        readers,
		apigen.OpPutSwarmSubnet:       writers,
		apigen.OpCreateNodeSwarm:      writers,
		apigen.OpListShares:              readers,
		apigen.OpListDeviceClientVersions: readers,
		apigen.OpPutDeviceEntrance:       writers,
		apigen.OpDeleteDeviceEntrance: writers,
		apigen.OpPutShare:             writers,
		apigen.OpDeleteShare:          writers,
		apigen.OpPutShareUploadLimit:  writers,
		apigen.OpPutShareUse:          writers,
		apigen.OpListNodePaths:        readers,
		apigen.OpListNodeImages:       readers,
		apigen.OpListNodeVolumes:      readers,
		apigen.OpListNodeConfigs:      readers,
		apigen.OpListNodeSecrets:      readers,
		apigen.OpGetAgentRollout:      readers,
		apigen.OpRetryAgentRollout:    writers,

		apigen.OpListDirectConnections:  readers,
		apigen.OpPutDirectConnection:    readers, // they open no port; who says to use any address
		apigen.OpDeleteDirectConnection: readers,
		apigen.OpListSuggestions:        readers,
		apigen.OpAcceptSuggestion:       readers,
		apigen.OpDismissSuggestion:      readers,

		apigen.OpListAllotments:     readers,
		apigen.OpPutAllotment:       writers,
		apigen.OpDeleteAllotment:    writers,
		apigen.OpPutAllotmentsState: writers,

		apigen.OpGetNodeMaintenance:        readers,
		apigen.OpPutNodeMaintenance:        writers,
		apigen.OpEndNodeMaintenance:        writers,
		apigen.OpListMaintenanceSchedules:  readers,
		apigen.OpAddMaintenanceSchedule:    writers,
		apigen.OpRemoveMaintenanceSchedule: writers,
		apigen.OpEndMaintenanceOccurrence:  writers,

		apigen.OpStreamLive:            readers,
		apigen.OpListContainers:        readers,
		apigen.OpGetContainer:          readers,
		apigen.OpGetContainerLogs:      readers,
		apigen.OpGetContainerUsage:     readers,
		apigen.OpListOrphans:           readers,
		apigen.OpPutContainer:          writers,
		apigen.OpGiveUpContainer:       writers,
		apigen.OpStartContainer:        writers,
		apigen.OpStopContainer:         writers,
		apigen.OpPutContainerMemory:    writers,
		apigen.OpRemoveContainerVolume: writers,
		apigen.OpRemoveOrphan:          writers,

		apigen.OpListServices:         readers,
		apigen.OpGetService:           readers,
		apigen.OpListServiceResults:   readers,
		apigen.OpGetServiceLogs:       readers,
		apigen.OpListSwarms:           readers,
		apigen.OpListSwarmVolumeNodes: readers,
		apigen.OpPutService:           writers,
		apigen.OpRemoveService:        writers,
		apigen.OpRestartService:       writers,
		apigen.OpRollBackService:      writers,
		apigen.OpCompareService:       writers,
		apigen.OpPutServiceReplicas:   writers,
		apigen.OpTakeOverService:      writers,
		apigen.OpHandBackService:      writers,

		apigen.OpOpenTerminal:  writers,
		apigen.OpListTerminals: readers,
		apigen.OpGetTerminal:   readers,
		apigen.OpCloseTerminal: writers,
	})
	apigen.RegisterNodes(mux, d, func(op apicall.Operation, next http.Handler) http.Handler {
		if op == apigen.OpRunCleanup {
			next = plainRun(next)
		}
		return signedIn(op, next)
	}, d.failed, wire)
	apigen.RegisterTerminals(mux, d, signedIn, d.failed, wire)
	apigen.RegisterDirectConnections(mux, d, signedIn, d.failed, wire)
	apigen.RegisterContainers(mux, d, signedIn, d.failed, wire)
	apigen.RegisterAllotments(mux, d, signedIn, d.failed, wire)
	apigen.RegisterMaintenance(mux, d, signedIn, d.failed, wire)
	apigen.RegisterServices(mux, d, signedIn, d.failed, wire)
	apigen.RegisterSuggestions(mux, d, signedIn, d.failed, wire)
	// Each looks itself whose devices the caller may have: a person has their own ones without any role.
	// listDeviceClientVersions is a non-PII aggregate for platform services and uses role checks instead.
	apigen.RegisterDevices(mux, d, func(op apicall.Operation, next http.Handler) http.Handler {
		if op == apigen.OpListDeviceClientVersions {
			return signedIn(op, next)
		}
		return d.Auth.Middleware()(next)
	}, d.failed, wire)
	apigen.RegisterAgents(mux, d, apicall.Open, d.failed, wire) // each call checks its token
	apigen.RegisterNames(mux, d, apicall.Open, d.failed, wire)
	apigen.RegisterJoining(signing{mux, d}, d, apicall.Open, d.failed, wire)
	registerPrograms(mux, d)
}

// The roles, beside qits:system, which may call everything.
var (
	readers = []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:desk", "qits:agent"}
	writers = []string{"qits:admin", "qits:admin-agent", "qits:desk-admin"}
)

// status is the status of each refusal.
var status = map[string]int{
	"invalid-request": 400, "agent-refused": 401, "clock-skew": 401, "token-replayed": 401, "token-refused": 403, "unknown-node": 404, "no-direct-connection": 404, "unknown-suggestion": 404, "unknown-schedule": 404, "not-holding": 409, "other-occurrence": 409,
	"key-in-use": 409, "too-many-gateways": 409, "address-not-reported": 409, "admin-only": 409, "suggestion-not-open": 409, "not-stopped": 409, "outside-unavailable": 409,
	"directory-refused": 403, "directory-in-use": 409, "unknown-container": 404, "other-container": 403, "unknown-volume": 404, "unknown-orphan": 404, "unknown-question": 404,
	"no-space": 409, "no-memory-limit": 409, "ended": 409, "node-unfit": 409, "secrets-lost": 409, "volume-in-use": 409, "node-away": 503, "no-answer": 504,
	"unknown-service": 404, "unknown-swarm": 404, "update-running": 409, "name-taken": 409, "name-fixed": 409, "swarm-away": 409, "too-large": 409,
	"platform-host": 409, "in-swarm": 409, "switch-running": 409, "no-subnet": 409, "no-docker": 409, "subnets-unknown": 409, "subnet-conflict": 409,
	"no-share": 404, "no-manager": 409, "no-such-network": 409, "share-in-use": 409, "not-joined": 409, "already-on": 409, "no-passed-trial": 409,
	"people-only": 403, "owner-refused": 403, "other-device": 403, "unknown-device": 404, "key-removed": 409, "id-in-use": 409, "too-many-devices": 409, "too-many-additions": 429, "owner-deleted": 409, "device-removed": 409, "no-entrance": 409, "entrance-elsewhere": 409,
	"no-version-before": 409, "agent-too-old": 409, "no-public-address": 409, "no-shared-dns": 409,
	"no-mirror": 409, "not-managed": 409, "cleanup-running": 409, "cleanup-off": 409,
	"backup-host-conflict": 409, "port-443-in-use": 409, "is-backup-host": 409,
	"has-containers": 409, "has-services": 409, "has-allotments": 409, "has-leftovers": 409,
	"unknown-terminal": 404, "container-not-running": 409, "terminal-limit-reached": 409, "terminal-unavailable": 503,
	"public-endpoint-unsupported": 409, "not-a-public-endpoint": 409, "enrollment-not-open": 409, "hmac-mismatch": 403,
	"rate-limited": 429, "network-full": 503, "unavailable": 503,
}

// refused gives the answer for a refusal by its status, or the error back.
func refused[A any](err error, answers map[int]func(apigen.Problem) A) (none A, _ error) {
	var refusal *nodes.Refusal
	if !errors.As(err, &refusal) {
		return none, err
	}
	answer, ok := answers[status[refusal.Code]]
	if !ok {
		return none, err
	}
	return answer(apigen.Problem{Code: refusal.Code, Message: refusal.Message, Conflicts: refusal.Conflicts,
		Node: refusal.Node, Nodes: refusal.Nodes, FreeMemoryNeededMb: refusal.FreeMemoryNeededMb, Maintenance: refusal.Maintenance}), nil
}

type problems[A any] = map[int]func(apigen.Problem) A

// withTime tells an agent whose clock is wrong the time.
func withTime[A any](d Deps, answer func(apigen.Problem) A) func(apigen.Problem) A {
	return func(p apigen.Problem) A {
		if p.Code == nodes.ErrClockSkew.Code {
			now := d.Nodes.Now().UTC().Truncate(time.Second)
			p.ServerTime = &now
		}
		return answer(p)
	}
}

// unreadable is the refusal of a body that cannot be read. It does not repeat the body, which may hold a
// token.
func unreadable(err error) error {
	var enum *apicall.EnumError
	if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
		return nodes.Invalid("the body is larger than %d bytes", tooLarge.Limit)
	} else if errors.As(err, &enum) {
		return nodes.Invalid("%.80q is no %s", enum.Value, enum.Enum)
	}
	return nodes.Invalid("the body is not the JSON this operation takes")
}

func by(ctx context.Context) string { return auth.ClaimsFrom(ctx).Subject }

// service is the caller when it is a service that calls for itself, else "".
func service(ctx context.Context) string {
	if claims := auth.ClaimsFrom(ctx); claims.PlainServiceClient() {
		return claims.Subject
	}
	return ""
}

// who is the caller, and whether it may use an address that no agent reports.
func who(ctx context.Context) nodes.Who {
	claims := auth.ClaimsFrom(ctx)
	return nodes.Who{Subject: claims.Subject, AnyAddress: slices.ContainsFunc(append([]string{auth.RoleSystem}, writers...), claims.HasRole)}
}

func (d Deps) ListNodes(ctx context.Context, _ apigen.ListNodesCall) (none apigen.ListNodesAnswer, _ error) {
	list, err := d.Nodes.List(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListNodes200(list), nil
}

func (d Deps) ListAgentPins(ctx context.Context, _ apigen.ListAgentPinsCall) (none apigen.ListAgentPinsAnswer, _ error) {
	pins, err := d.Nodes.AgentPins(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListAgentPins200(pins), nil
}

func (d Deps) GetNode(ctx context.Context, call apigen.GetNodeCall) (apigen.GetNodeAnswer, error) {
	node, err := d.Nodes.Get(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.GetNodeAnswer]{404: apigen.GetNode404})
	}
	return apigen.GetNode200(node), nil
}

func (d Deps) GetNodeDiskHistory(ctx context.Context, call apigen.GetNodeDiskHistoryCall) (apigen.GetNodeDiskHistoryAnswer, error) {
	hours := nodes.DiskHistoryDefaultHours
	h, err := call.Hours()
	if err != nil {
		err = nodes.Invalid("hours must be a whole number from %d to %d", nodes.DiskHistoryMinHours, nodes.DiskHistoryMaxHours)
	} else if h != nil {
		hours = int(*h)
	}
	var out apigen.NodeDiskHistory
	if err == nil {
		out, err = d.Nodes.DiskHistory(ctx, call.Node(), hours)
	}
	if err != nil {
		return refused(err, problems[apigen.GetNodeDiskHistoryAnswer]{
			400: apigen.GetNodeDiskHistory400,
			404: apigen.GetNodeDiskHistory404,
		})
	}
	return apigen.GetNodeDiskHistory200(out), nil
}

func (d Deps) RemoveNode(ctx context.Context, call apigen.RemoveNodeCall) (apigen.RemoveNodeAnswer, error) {
	node, err := d.Nodes.Remove(ctx, call.Node(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.RemoveNodeAnswer]{404: apigen.RemoveNode404, 409: apigen.RemoveNode409})
	}
	return apigen.RemoveNode200(node), nil
}

func (d Deps) CreateNode(ctx context.Context, call apigen.CreateNodeCall) (apigen.CreateNodeAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.Create(ctx, body.Name, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.CreateNodeAnswer]{400: apigen.CreateNode400, 409: apigen.CreateNode409})
	}
	return apigen.CreateNode201(node), nil
}

func (d Deps) PutNodeName(ctx context.Context, call apigen.PutNodeNameCall) (apigen.PutNodeNameAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.Rename(ctx, call.Node(), body.Name, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutNodeNameAnswer]{400: apigen.PutNodeName400, 404: apigen.PutNodeName404, 409: apigen.PutNodeName409})
	}
	return apigen.PutNodeName200(node), nil
}

func (d Deps) DeleteNode(ctx context.Context, call apigen.DeleteNodeCall) (apigen.DeleteNodeAnswer, error) {
	leave, err := call.LeaveBehind()
	var deleted apigen.DeletedNode
	if err != nil {
		err = nodes.Invalid("leaveBehind is true or false")
	} else {
		deleted, err = d.Nodes.Delete(ctx, call.Node(), leave != nil && *leave, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.DeleteNodeAnswer]{400: apigen.DeleteNode400, 404: apigen.DeleteNode404, 409: apigen.DeleteNode409})
	}
	return apigen.DeleteNode200(deleted), nil
}

func (d Deps) RevokeJoinToken(ctx context.Context, call apigen.RevokeJoinTokenCall) (apigen.RevokeJoinTokenAnswer, error) {
	node, err := d.Nodes.Uninvite(ctx, call.Node(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.RevokeJoinTokenAnswer]{404: apigen.RevokeJoinToken404, 409: apigen.RevokeJoinToken409})
	}
	return apigen.RevokeJoinToken200(node), nil
}

func (d Deps) PutPublicAddresses(ctx context.Context, call apigen.PutPublicAddressesCall) (apigen.PutPublicAddressesAnswer, error) {
	body, err := call.Body(maxList)
	var node apigen.Node
	switch {
	case err != nil:
		err = unreadable(err)
	case body.Addresses == nil:
		err = nodes.Invalid("addresses is missing; [] records none")
	default:
		node, err = d.Nodes.PutPublicAddresses(ctx, call.Node(), body.Addresses, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutPublicAddressesAnswer]{
			400: apigen.PutPublicAddresses400, 404: apigen.PutPublicAddresses404, 409: apigen.PutPublicAddresses409})
	}
	return apigen.PutPublicAddresses200(node), nil
}

func (d Deps) PutAllowedPorts(ctx context.Context, call apigen.PutAllowedPortsCall) (apigen.PutAllowedPortsAnswer, error) {
	body, err := call.Body(maxList)
	var node apigen.Node
	switch {
	case err != nil:
		err = unreadable(err)
	case body.Ports == nil:
		err = nodes.Invalid("ports is missing; [] allows none")
	default:
		node, err = d.Nodes.PutAllowedPorts(ctx, call.Node(), body.Ports, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutAllowedPortsAnswer]{400: apigen.PutAllowedPorts400, 404: apigen.PutAllowedPorts404, 409: apigen.PutAllowedPorts409})
	}
	return apigen.PutAllowedPorts200(node), nil
}

func (d Deps) PutProxy(ctx context.Context, call apigen.PutProxyCall) (apigen.PutProxyAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else if body.State == (apigen.ProxyState{}) {
		err = nodes.Invalid("state is missing: on or off")
	} else {
		node, err = d.Nodes.PutProxy(ctx, call.Node(), body.State == apigen.ProxyStateOn, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutProxyAnswer]{400: apigen.PutProxy400, 404: apigen.PutProxy404, 409: apigen.PutProxy409})
	}
	return apigen.PutProxy200(node), nil
}

func (d Deps) PutMemoryLimit(ctx context.Context, call apigen.PutMemoryLimitCall) (apigen.PutMemoryLimitAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.PutMemoryLimit(ctx, call.Node(), body.MemoryLimitMb, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutMemoryLimitAnswer]{400: apigen.PutMemoryLimit400, 404: apigen.PutMemoryLimit404, 409: apigen.PutMemoryLimit409})
	}
	return apigen.PutMemoryLimit200(node), nil
}

func (d Deps) PutUsableMemory(ctx context.Context, call apigen.PutUsableMemoryCall) (apigen.PutUsableMemoryAnswer, error) {
	body, err := call.Body(maxBody)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.PutUsableMemory(ctx, call.Node(), &body.UsableMemoryMb, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutUsableMemoryAnswer]{400: apigen.PutUsableMemory400, 404: apigen.PutUsableMemory404, 409: apigen.PutUsableMemory409})
	}
	return apigen.PutUsableMemory200(node), nil
}

func (d Deps) DeleteUsableMemory(ctx context.Context, call apigen.DeleteUsableMemoryCall) (apigen.DeleteUsableMemoryAnswer, error) {
	node, err := d.Nodes.PutUsableMemory(ctx, call.Node(), nil, by(ctx))
	if err != nil {
		return refused(err, problems[apigen.DeleteUsableMemoryAnswer]{404: apigen.DeleteUsableMemory404, 409: apigen.DeleteUsableMemory409})
	}
	return apigen.DeleteUsableMemory200(node), nil
}

func (d Deps) CreateJoinToken(ctx context.Context, call apigen.CreateJoinTokenCall) (apigen.CreateJoinTokenAnswer, error) {
	body, err := call.Body(maxBody)
	var token apigen.JoinToken
	outside := false
	var script *nodes.JoinScript
	if err != nil {
		err = unreadable(err)
	} else {
		rendered, sum, version, ok := d.renderJoinScript()
		if !ok {
			return apigen.CreateJoinToken503(noProgram).With("Retry-After", "60"), nil
		}
		script = &nodes.JoinScript{SHA256: sum, AgentVersion: version, Script: rendered}
		outside = body.Outside != nil && *body.Outside
		ttl := nodes.DefaultTTL
		if body.TTLMinutes != nil {
			ttl = time.Duration(*body.TTLMinutes) * time.Minute
		}
		token, err = d.invite(ctx, body, ttl, script, outside)
	}
	if err != nil {
		return refused(err, problems[apigen.CreateJoinTokenAnswer]{
			400: apigen.CreateJoinToken400, 404: apigen.CreateJoinToken404, 409: apigen.CreateJoinToken409, 503: apigen.CreateJoinToken503})
	}
	token.Line = d.joinLine(token.Token, script.SHA256, outside)
	return apigen.CreateJoinToken201(token).With("Cache-Control", "no-store"), nil
}

// invite makes the token. For a machine outside the public address stays open from the question whether it is until the
// token is stored, which then keeps it open.
func (d Deps) invite(ctx context.Context, body apigen.JoinTokenRequest, ttl time.Duration, script *nodes.JoinScript, outside bool) (apigen.JoinToken, error) {
	var open func(context.Context, string) error
	if outside {
		release := func() {}
		defer func() { release() }()
		open = func(ctx context.Context, key string) error {
			if d.Outside.Join == "" {
				return nodes.NotOutside("a machine outside cannot join yet: this service has no public address. " + outsideAdvice)
			}
			if d.Hold != nil {
				release = d.Hold()
			}
			return d.Outside.open(ctx, key)
		}
	}
	return d.Nodes.Invite(ctx, body.Target, body.Create != nil && *body.Create, ttl, body.MemoryLimitMb, by(ctx), script, open)
}

func (d Deps) Join(ctx context.Context, call apigen.JoinCall) (apigen.JoinAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	var list apigen.PeerList
	body, err := call.Body(maxBody)
	if err != nil {
		err = unreadable(err)
	} else {
		list, err = d.Nodes.Join(ctx, body.Token, nodes.Keys{Tunnel: body.PublicKey, Signing: body.SigningKey})
	}
	if errors.Is(err, nodes.ErrTokenRefused) && !d.Limits.refusedJoin() {
		err = nodes.ErrRateLimited
	}
	if err == nil {
		return apigen.Join200(list).With("Cache-Control", "no-store"), nil
	}
	answer, err := refused(err, problems[apigen.JoinAnswer]{
		400: apigen.Join400, 403: apigen.Join403, 409: apigen.Join409, 429: later(apigen.Join429), 503: apigen.Join503})
	if err != nil {
		d.Log.ErrorContext(ctx, "a join failed", "error", err)
		return apigen.Join503(unavailable), nil
	}
	return answer, nil
}

var unavailable = apigen.Problem{Code: "unavailable", Message: "the service cannot work now: try again"}

// ListNames answers the format of docs/name-sources.md of qits-deployments-goservice. qits-dns keeps the
// names it has after every answer but a whole list.
func (d Deps) ListNames(ctx context.Context, call apigen.ListNamesCall) (apigen.ListNamesAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	project := call.Project()
	if project == "" {
		return apigen.ListNames400(apigen.Problem{Code: "invalid-request", Message: "give one project, by its slug: ?project=" + nodes.Project}), nil
	}
	if project != nodes.Project {
		return apigen.ListNames404(apigen.Problem{Code: "unknown-project", Message: "this service has the names of the project " + nodes.Project + " only"}), nil
	}
	names, err := d.Nodes.Names(ctx)
	if err != nil {
		d.Log.WarnContext(ctx, "the names cannot be answered; qits-dns keeps the ones it has", "error", err)
		return apigen.ListNames503(unavailable), nil
	}
	return apigen.ListNames200(apigen.NameList{Project: project, Names: names}).With("Cache-Control", "no-store"), nil
}

// agent is the node whose agent signed token.
func (d Deps) agent(ctx context.Context, token string) (nodes.Agent, error) {
	return d.signer(ctx, token, d.Limits.callOf)
}

// dockerAgent is the same for a call of the agent's second process, the one that has the containers.
func (d Deps) dockerAgent(ctx context.Context, token string) (nodes.Agent, error) {
	return d.signer(ctx, token, d.Limits.dockerCallOf)
}

func (d Deps) signer(ctx context.Context, token string, allow func(node string) bool) (nodes.Agent, error) {
	agent, err := d.Nodes.Authenticate(ctx, token, allow)
	if errors.Is(err, nodes.ErrAgentRefused) && !d.Limits.refusedCall() {
		err = nodes.ErrRateLimited
	}
	return agent, err
}

func (d Deps) GetAgentPeers(ctx context.Context, call apigen.GetAgentPeersCall) (apigen.GetAgentPeersAnswer, error) {
	agent, err := d.agent(ctx, call.NodesAgentToken())
	var wait time.Duration
	if err == nil {
		wait, err = waitOf(call.Prefer(), call.IfNoneMatch())
	}
	var found *nodes.Tagged
	if err == nil {
		found, err = d.Nodes.Peers(ctx, agent, call.IfNoneMatch(), wait)
	}
	if err != nil {
		return refused(err, problems[apigen.GetAgentPeersAnswer]{400: apigen.GetAgentPeers400, 401: withTime(d, apigen.GetAgentPeers401), 429: later(apigen.GetAgentPeers429)})
	}
	if found == nil {
		return apigen.GetAgentPeers304().With("ETag", call.IfNoneMatch()), nil
	}
	return apigen.GetAgentPeers200(found.List).With("ETag", found.Tag).With("Cache-Control", "no-store"), nil
}

func (d Deps) PutAgentReport(ctx context.Context, call apigen.PutAgentReportCall) (apigen.PutAgentReportAnswer, error) {
	agent, err := d.agent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.AgentReport
		switch body, err = call.Body(maxReport); {
		case err != nil:
			err = unreadable(err)
		case body.Addresses == nil || body.Paths == nil:
			err = nodes.Invalid("addresses or paths is missing; [] is none")
		default:
			err = d.Nodes.Report(ctx, agent, body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentReportAnswer]{400: apigen.PutAgentReport400, 401: withTime(d, apigen.PutAgentReport401), 429: later(apigen.PutAgentReport429)})
	}
	return apigen.PutAgentReport204(), nil
}

func (d Deps) PutAgentResources(ctx context.Context, call apigen.PutAgentResourcesCall) (apigen.PutAgentResourcesAnswer, error) {
	agent, err := d.agent(ctx, call.NodesAgentToken())
	if err == nil {
		var body apigen.AgentResources
		if body, err = call.Body(maxResources); err != nil {
			err = unreadable(err)
		} else {
			err = d.Nodes.PutResources(ctx, agent, body)
		}
	}
	if err != nil {
		return refused(err, problems[apigen.PutAgentResourcesAnswer]{400: apigen.PutAgentResources400, 401: withTime(d, apigen.PutAgentResources401), 429: later(apigen.PutAgentResources429)})
	}
	return apigen.PutAgentResources204(), nil
}

func (d Deps) ListNodeResources(ctx context.Context, _ apigen.ListNodeResourcesCall) (none apigen.ListNodeResourcesAnswer, _ error) {
	list, err := d.Nodes.Resources(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListNodeResources200(list), nil
}

func (d Deps) ListNodePaths(ctx context.Context, call apigen.ListNodePathsCall) (apigen.ListNodePathsAnswer, error) {
	paths, err := d.Nodes.Paths(ctx, call.Node())
	if err != nil {
		return refused(err, problems[apigen.ListNodePathsAnswer]{404: apigen.ListNodePaths404})
	}
	return apigen.ListNodePaths200(paths), nil
}

func (d Deps) ListDirectConnections(ctx context.Context, _ apigen.ListDirectConnectionsCall) (none apigen.ListDirectConnectionsAnswer, _ error) {
	list, err := d.Nodes.DirectConnections(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListDirectConnections200(list), nil
}

func (d Deps) PutDirectConnection(ctx context.Context, call apigen.PutDirectConnectionCall) (apigen.PutDirectConnectionAnswer, error) {
	body, err := call.Body(maxBody)
	var direct apigen.DirectConnection
	if err != nil {
		err = unreadable(err)
	} else {
		direct, err = d.Nodes.Connect(ctx, call.Caller(), call.Callee(), body.Address, body.Port, who(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutDirectConnectionAnswer]{
			400: apigen.PutDirectConnection400, 404: apigen.PutDirectConnection404, 409: apigen.PutDirectConnection409})
	}
	return apigen.PutDirectConnection200(direct), nil
}

func (d Deps) DeleteDirectConnection(ctx context.Context, call apigen.DeleteDirectConnectionCall) (apigen.DeleteDirectConnectionAnswer, error) {
	if err := d.Nodes.Disconnect(ctx, call.Caller(), call.Callee(), who(ctx)); err != nil {
		return refused(err, problems[apigen.DeleteDirectConnectionAnswer]{404: apigen.DeleteDirectConnection404, 409: apigen.DeleteDirectConnection409})
	}
	return apigen.DeleteDirectConnection204(), nil
}

func (d Deps) ListSuggestions(ctx context.Context, _ apigen.ListSuggestionsCall) (none apigen.ListSuggestionsAnswer, _ error) {
	list, err := d.Nodes.Suggestions(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListSuggestions200(list), nil
}

func (d Deps) AcceptSuggestion(ctx context.Context, call apigen.AcceptSuggestionCall) (apigen.AcceptSuggestionAnswer, error) {
	direct, err := d.Nodes.Accept(ctx, call.Suggestion(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.AcceptSuggestionAnswer]{404: apigen.AcceptSuggestion404, 409: apigen.AcceptSuggestion409})
	}
	return apigen.AcceptSuggestion200(direct), nil
}

func (d Deps) DismissSuggestion(ctx context.Context, call apigen.DismissSuggestionCall) (apigen.DismissSuggestionAnswer, error) {
	suggestion, err := d.Nodes.Dismiss(ctx, call.Suggestion(), by(ctx))
	if err != nil {
		return refused(err, problems[apigen.DismissSuggestionAnswer]{404: apigen.DismissSuggestion404, 409: apigen.DismissSuggestion409})
	}
	return apigen.DismissSuggestion200(suggestion), nil
}

// waitOf reads "wait=<seconds>" of a Prefer header (RFC 7240). Other preferences are left alone.
func waitOf(prefer, known string) (time.Duration, error) {
	for _, preference := range strings.Split(prefer, ",") {
		name, value, _ := strings.Cut(preference, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "wait") {
			continue
		}
		seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 31)
		if err != nil {
			return 0, nodes.Invalid("Prefer: wait takes seconds, 0 to %d", int(nodes.MaxWait.Seconds()))
		}
		if known == "" {
			return 0, nil
		}
		return min(time.Duration(seconds)*time.Second, nodes.MaxWait), nil
	}
	return 0, nil
}

// failed is the body of a 500.
func (d Deps) failed(r *http.Request, err error) any {
	if httpx.CallerGone(r, err) {
		d.Log.DebugContext(r.Context(), "the caller went away", "method", r.Method, "path", r.URL.Path)
	} else {
		d.Log.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	return apigen.Problem{Code: "internal", Message: "internal error"}
}
