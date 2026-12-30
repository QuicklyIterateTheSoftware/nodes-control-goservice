// Package config reads the service's settings from the environment.
package config

import (
	_ "embed" // the pins
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config is everything a deployment can set.
type Config struct {
	Domain      string        // QITS_DOMAIN
	Environment string        // QITS_ENVIRONMENT
	Addr        string        // QITS_HTTP_ADDR
	TLSAddr     string        // QITS_TLS_ADDR
	TLS         bool          // QITS_INGRESS_TLS_ENABLED
	Gate        bool          // QITS_INGRESS_AUTH_ENABLED
	CORS        bool          // QITS_INGRESS_CORS_ENABLED
	SystemURL   string        // QITS_NODES_SYSTEM_URL
	IdpURL      string        // QITS_RESOURCE_IDP_URL
	StoreURL    string        // QITS_NODES_ARTIFACTS_URL: the store that has the releases of the agent
	ReleaseURL  string        // QITS_NODES_RELEASE_URL: qits-release-service, for daemon release-signing public keys
	MgmtCAPEM   string        // QITS_TRUST_ANCHORS: platform CA bundle PEM for public-endpoint management mTLS
	SyncEvery   time.Duration // QITS_NODES_SYNC_EVERY: how often the targets are read without an event
	// OrphanVolumesFor is how long the volumes of a container that was given up are kept: QITS_NODES_ORPHAN_VOLUMES_FOR
	OrphanVolumesFor time.Duration
	// RemoveUnused has the agents remove what is unused, and not only report it: QITS_NODES_CLEANUP is remove, the default, and not report
	RemoveUnused bool
	// OwnUpdates has the agents update themselves: QITS_NODES_AGENT_UPDATES is agent, the default, and not runner
	OwnUpdates bool
	// UnusedImagesFor is how long something has to be unused before it is due: QITS_NODES_UNUSED_IMAGES_FOR
	UnusedImagesFor time.Duration
	// CoreServices are the names in Docker of the swarm services whose memory is never a reason to refuse them, separated by commas: QITS_NODES_CORE_SERVICES
	CoreServices string
	// GlancesImage is the image that an agent runs for a machine's load view: QITS_NODES_GLANCES_IMAGE.
	GlancesImage string
	// RefuseProjectRootMount refuses container directory mounts of bare /srv/<project> once qits-workspaces migrates (nodes-158): QITS_NODES_REFUSE_PROJECT_ROOT_MOUNT.
	RefuseProjectRootMount bool
}

// core are the applications that everything else needs to be repaired: the way in, sign-in, names, databases, deployments and this service.
var core = []string{"qits-gateway", "qits-idp-goservice", "qits-dns", "qits-oci-postgresql-private", "qits-deployments-goservice", "nodes-control"}

var coreServices = regexp.MustCompile(`^[a-zA-Z0-9_-]+(,[a-zA-Z0-9_-]+)*$`)

// Deployer is the service that runs the swarm services of the platform, as the subject of its token.
func (c Config) Deployer() string { return c.Environment + "-qits-deployments-goservice" }

// Orchestrator is the service that runs backup and restore containers across projects, as the subject of its token.
func (c Config) Orchestrator() string { return c.Environment + "-qits-orchestrator-goservice" }

//go:embed Dockerfile.pins
var pins string

var (
	mirrorPin  = regexp.MustCompile(`(?m)^ARG MIRROR_NODE=\S+/qits/qits-mirror-node-go:(\S+)$`)
	glancesPin = regexp.MustCompile(`(?m)^ARG GLANCES=registry\.qits\.\$\{QITS_DOMAIN\}/(\S+)$`)
)

// MirrorVersion is the release of the mirror that this one of the service is made with.
func MirrorVersion() string {
	if m := mirrorPin.FindStringSubmatch(pins); m != nil {
		return m[1]
	}
	return "" // a test looks that it never is
}

// GlancesImage is the image for a machine's load view in the registry of domain.
func GlancesImage(domain string) string {
	if m := glancesPin.FindStringSubmatch(pins); m != nil {
		return "registry.qits." + domain + "/" + m[1]
	}
	return "" // a test looks that it never is
}

// Load reads the environment. QITS_DOMAIN and QITS_ENVIRONMENT have no default.
func Load() (Config, error) {
	c := Config{
		Domain:      text("QITS_DOMAIN", ""),
		Environment: text("QITS_ENVIRONMENT", ""),
		Addr:        text("QITS_HTTP_ADDR", ":8080"),
		TLSAddr:     text("QITS_TLS_ADDR", ":443"),
	}
	if c.Domain == "" {
		return Config{}, fmt.Errorf("QITS_DOMAIN is not set")
	}
	if c.Environment == "" {
		return Config{}, fmt.Errorf("QITS_ENVIRONMENT is not set")
	}
	c.SystemURL = strings.TrimRight(text("QITS_NODES_SYSTEM_URL", "https://system.qits."+c.Domain+"/system"), "/")
	c.IdpURL = strings.TrimRight(text("QITS_RESOURCE_IDP_URL", "https://idp.qits."+c.Domain+"/idp"), "/")
	c.StoreURL = strings.TrimRight(text("QITS_NODES_ARTIFACTS_URL", "https://registry.qits."+c.Domain+"/artifacts"), "/")
	c.ReleaseURL = strings.TrimRight(text("QITS_NODES_RELEASE_URL", "https://release.qits."+c.Domain+"/release"), "/")
	c.MgmtCAPEM = strings.TrimSpace(os.Getenv("QITS_TRUST_ANCHORS"))
	for key, into := range map[string]*bool{
		"QITS_INGRESS_TLS_ENABLED": &c.TLS, "QITS_INGRESS_AUTH_ENABLED": &c.Gate, "QITS_INGRESS_CORS_ENABLED": &c.CORS,
	} {
		v, err := strconv.ParseBool(text(key, "true"))
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", key, err)
		}
		*into = v
	}
	var err error
	if c.SyncEvery, err = time.ParseDuration(text("QITS_NODES_SYNC_EVERY", "3m")); err != nil || c.SyncEvery <= 0 {
		return Config{}, fmt.Errorf("QITS_NODES_SYNC_EVERY: want a positive duration such as 3m")
	}
	if c.OrphanVolumesFor, err = time.ParseDuration(text("QITS_NODES_ORPHAN_VOLUMES_FOR", "168h")); err != nil || c.OrphanVolumesFor <= 0 {
		return Config{}, fmt.Errorf("QITS_NODES_ORPHAN_VOLUMES_FOR: want a positive duration such as 168h")
	}
	switch cleanup := text("QITS_NODES_CLEANUP", "remove"); cleanup {
	case "report", "remove":
		c.RemoveUnused = cleanup == "remove"
	default:
		return Config{}, fmt.Errorf("QITS_NODES_CLEANUP: want report or remove")
	}
	// The way back to the runners is the revert of the release that made agent the default. It changes nothing of the agent (nodes-17).
	switch updates := text("QITS_NODES_AGENT_UPDATES", "agent"); updates {
	case "runner", "agent":
		c.OwnUpdates = updates == "agent"
	default:
		return Config{}, fmt.Errorf("QITS_NODES_AGENT_UPDATES: want runner or agent")
	}
	if c.UnusedImagesFor, err = time.ParseDuration(text("QITS_NODES_UNUSED_IMAGES_FOR", "24h")); err != nil ||
		c.UnusedImagesFor < time.Minute || c.UnusedImagesFor%time.Second != 0 {
		return Config{}, fmt.Errorf("QITS_NODES_UNUSED_IMAGES_FOR: want whole seconds and at least 1m, such as 24h")
	}
	var names []string
	for _, name := range core {
		names = append(names, c.Environment+"-"+name)
	}
	if c.CoreServices = text("QITS_NODES_CORE_SERVICES", strings.Join(names, ",")); !coreServices.MatchString(c.CoreServices) {
		return Config{}, fmt.Errorf("QITS_NODES_CORE_SERVICES: want the names of swarm services with commas between them, and no spaces")
	}
	c.GlancesImage = text("QITS_NODES_GLANCES_IMAGE", GlancesImage(c.Domain))
	if c.RefuseProjectRootMount, err = strconv.ParseBool(text("QITS_NODES_REFUSE_PROJECT_ROOT_MOUNT", "false")); err != nil {
		return Config{}, fmt.Errorf("QITS_NODES_REFUSE_PROJECT_ROOT_MOUNT: %w", err)
	}
	return c, nil
}

func text(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
