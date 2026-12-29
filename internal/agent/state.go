package agent

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	stateVersion = 1
	maxState     = 4 << 20 // a list has at most 1 MiB
)

// State is what the agent keeps on disk, in one file that only its own user and root can read. It has the private
// keys: it is never logged or printed.
type State struct {
	Version int `json:"version"`
	// URL is that of the control service, a name and not an address.
	URL string `json:"url"`
	// Audience is whom the agent's tokens are for, when it is another name than the one that URL gives.
	Audience string `json:"audience,omitempty"`
	// WireGuard is the private key of the tunnels, and Signing the seed of the key that signs the calls.
	WireGuard []byte `json:"wireguard"`
	Signing   []byte `json:"signing"`
	// Token is a hash of the join token that was used last: a container finds the same one at each start.
	Token string `json:"token,omitempty"`
	// Port is the UDP port, 0 before the first start.
	Port int `json:"port"`
	// List is the last good peer list as it came, and ETag its version. Without a list the machine has not joined.
	List json.RawMessage `json:"list,omitempty"`
	ETag string          `json:"etag,omitempty"`
	// Addresses are the last ones of the control service, for when the DNS does not answer.
	Addresses []netip.Addr `json:"addresses,omitempty"`
	// Results are those of the tests that the list asks for.
	Results []control.TestResult `json:"results,omitempty"`
}

// ErrNotJoined is of a machine without a list.
var ErrNotJoined = errors.New("this machine has not joined: run `nodes-agent join`")

// File is the state's file in a directory.
func File(dir string) string { return filepath.Join(dir, "state.json") }

// Load reads the state in dir. It is a fs.ErrNotExist when there is none. A state that cannot be read is an error and
// stays where it is: a new key would be another node.
func Load(dir string) (*State, error) {
	raw, err := statefile.Read(File(dir), maxState)
	if err != nil {
		return nil, err
	}
	s := &State{}
	// The library's error can have a part of the content in it.
	if json.Unmarshal(raw, s) != nil || s.Version != stateVersion || len(s.WireGuard) != 32 || len(s.Signing) != ed25519.SeedSize || checkURL(s.URL) != nil {
		return nil, fmt.Errorf("%s is damaged, or of another version: join again with a new token to replace it", File(dir))
	}
	return s, nil
}

// Save writes the state so that a crash leaves the old one or the new one.
func (s *State) Save(dir string) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return errors.New("the state cannot be written as JSON")
	}
	return statefile.Write(File(dir), raw)
}

// newState has new keys.
func newState(url string) (*State, error) {
	s := &State{Version: stateVersion, URL: url, Signing: make([]byte, ed25519.SeedSize)}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	s.WireGuard = key.Bytes()
	_, err = rand.Read(s.Signing)
	return s, err
}

// publicKeys are the public halves, base64.
func (s *State) publicKeys() (wireguard, signing string, err error) {
	key, err := ecdh.X25519().NewPrivateKey(s.WireGuard)
	if err != nil {
		return "", "", errors.New("the WireGuard key is none")
	}
	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()),
		base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(s.Signing).Public().(ed25519.PublicKey)), nil
}

func (s *State) list() (*control.List, error) {
	if len(s.List) == 0 {
		return nil, ErrNotJoined
	}
	key, _, err := s.publicKeys()
	if err != nil {
		return nil, err
	}
	return control.ParseList(s.List, key)
}

// checkURL takes https and a host only: the join token and the signed calls go there.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("the control service is given as https://nodes.<domain>, or for a join from outside as https://nodes.public.<domain>, with :8443 when the join line has it")
	}
	return nil
}

// home is the address of the control service for a machine that has joined at url: the public one is for the join only.
func home(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if domain, ok := strings.CutPrefix(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), "nodes.public."); ok {
		return "https://nodes." + domain
	}
	return raw
}

// audience is whom the agent's tokens are for: nodes-control.<domain>, while the service is reached at
// nodes.<domain>, the project's own host.
func (s *State) audience() string {
	return audienceOf(s.URL, s.Audience)
}

func audienceOf(rawURL, explicit string) string {
	if explicit != "" {
		return explicit
	}
	u, _ := url.Parse(rawURL)
	if domain, ok := strings.CutPrefix(u.Hostname(), "nodes."); ok {
		return "nodes-control." + domain
	}
	return u.Hostname()
}

// MemoryLimit is that of the saved list, in MiB.
func MemoryLimit(dir string) (int, error) {
	s, err := Load(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotJoined
	}
	if err != nil {
		return 0, err
	}
	l, err := s.list()
	if err != nil {
		return 0, err
	}
	return l.Self.MemoryMb, nil
}

// Name is the node's, "" before the first join.
func (s *State) Name() string {
	l, err := s.list()
	if err != nil {
		return ""
	}
	return l.Self.Name
}
