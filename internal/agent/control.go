package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	controlVersion = 1
	maxControl     = 64 << 10
)

// Control is the address of the control service and its audience, kept in a file that only root can write so that
// the unprivileged network process cannot redirect the root processes.
type Control struct {
	Version int `json:"version"`
	// URL is that of the control service, a name and not an address.
	URL string `json:"url"`
	// Audience is whom the agent's tokens are for, when it is another name than the one that URL gives.
	Audience string `json:"audience,omitempty"`
}

// ControlFile is the control file in a configuration directory.
func ControlFile(dir string) string { return filepath.Join(dir, "control.json") }

// audience is whom the agent's tokens are for, derived strictly from Control.URL when Audience is empty.
func (c *Control) audience() string { return audienceOf(c.URL, c.Audience) }

// LoadControl reads the root-only control file at path. It is a fs.ErrNotExist when there is none.
func LoadControl(path string) (*Control, error) {
	if path == "" {
		return nil, errors.New("the control file path is empty")
	}
	raw, err := statefile.Read(path, maxControl)
	if err != nil {
		return nil, err
	}
	c := &Control{}
	if json.Unmarshal(raw, c) != nil || c.Version != controlVersion || checkURL(c.URL) != nil {
		return nil, fmt.Errorf("%s is damaged, or of another version: join again with a new token to replace it", path)
	}
	return c, nil
}

// SaveControl validates rawURL, normalizes it with home, and writes the control file at path atomically.
func SaveControl(path, rawURL, audience string) error {
	if path == "" {
		return errors.New("the control file path is empty")
	}
	if err := checkURL(rawURL); err != nil {
		return err
	}
	raw, err := json.Marshal(&Control{Version: controlVersion, URL: home(rawURL), Audience: audience})
	if err != nil {
		return errors.New("the control file cannot be written as JSON")
	}
	return statefile.Write(path, raw)
}

// EnsureControl returns the control file at controlPath. When it does not exist yet on a node that joined before,
// it copies URL and Audience once from state.json atomically without overwriting; any other error is returned and
// never falls back to state.json.
func EnsureControl(stateDir, controlPath string) (*Control, error) {
	if controlPath == "" {
		return nil, errors.New("the control file path is empty")
	}
	c, err := LoadControl(controlPath)
	if err == nil {
		return c, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	s, err := Load(stateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotJoined
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.list(); err != nil {
		return nil, err
	}
	c = &Control{Version: controlVersion, URL: home(s.URL), Audience: s.Audience}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, errors.New("the control file cannot be written as JSON")
	}
	created, err := statefile.WriteOnce(controlPath, raw)
	if err != nil {
		return nil, err
	}
	if !created {
		return LoadControl(controlPath)
	}
	return c, nil
}
