package engine

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// Volume is one of Docker's.
type Volume struct {
	Name, Driver, Mountpoint string
	Labels                   map[string]string
	CreatedAt                time.Time
	// Directory is the one of the machine that it is, "" for one of Docker's own.
	Directory string
}

type volumeBody struct {
	Name, Driver, Mountpoint string
	Labels, Options          map[string]string
	CreatedAt                moment
	UsageData                *struct{ Size, RefCount int64 }
}

func (b volumeBody) volume() Volume {
	return Volume{Name: b.Name, Driver: b.Driver, Mountpoint: b.Mountpoint, Labels: b.Labels, CreatedAt: b.CreatedAt.Time, Directory: b.Options["device"]}
}

// Volumes lists them. Each label is "name" or "name=value"; a volume has to have all of them.
func (c *Client) Volumes(ctx context.Context, labels ...string) ([]Volume, error) {
	query := url.Values{}
	if len(labels) > 0 {
		query.Set("filters", filters(map[string][]string{"label": labels}))
	}
	var doc struct{ Volumes []volumeBody }
	if _, err := c.call(ctx, c.within(callTimeout), request{op: "list volumes", method: http.MethodGet, path: "/volumes", query: query}, maxList, &doc); err != nil {
		return nil, err
	}
	out := make([]Volume, 0, len(doc.Volumes))
	for _, v := range doc.Volumes {
		out = append(out, v.volume())
	}
	return out, nil
}

// Volume reads one by its name.
func (c *Client) Volume(ctx context.Context, name string) (Volume, error) {
	const op = "inspect volume"
	if err := checkWhole(op, name); err != nil {
		return Volume{}, err
	}
	var doc volumeBody
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/volumes/" + name}, maxInspect, &doc)
	return doc.volume(), err
}

// CreateVolume makes a local volume. When there is one of that name already, Docker answers with that one and changes nothing: only
// the labels of the answer tell whose it is.
func (c *Client) CreateVolume(ctx context.Context, name string, labels map[string]string) (Volume, error) {
	return c.createVolume(ctx, name, labels, nil)
}

func (c *Client) createVolume(ctx context.Context, name string, labels, options map[string]string) (Volume, error) {
	const op = "create volume"
	if err := checkWhole(op, name); err != nil {
		return Volume{}, err
	}
	body := struct {
		Name, Driver string
		Labels       map[string]string `json:",omitempty"`
		DriverOpts   map[string]string `json:",omitempty"`
	}{name, "local", labels, options}
	var doc volumeBody
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodPost, path: "/volumes/create", body: body}, maxInspect, &doc)
	return doc.volume(), err
}

// CreateDirectoryVolume makes a local volume that is a directory of the machine, which has to be there when a container that mounts the volume starts. One of that name stays as it is, as with
// CreateVolume: Volume.Directory tells what it is.
func (c *Client) CreateDirectoryVolume(ctx context.Context, name, directory string, labels map[string]string) (Volume, error) {
	return c.createVolume(ctx, name, labels, map[string]string{"type": "none", "o": "bind", "device": directory})
}

// RemoveVolume removes a volume with everything in it. 409: a container mounts it, also one that does not run.
func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	const op = "remove volume"
	if err := checkWhole(op, name); err != nil {
		return err
	}
	_, err := c.call(ctx, c.within(workTimeout), request{op: op, method: http.MethodDelete, path: "/volumes/" + name}, 0, nil)
	return err
}

// VolumeSize is what a volume takes on the disk.
type VolumeSize struct {
	Name   string
	Labels map[string]string
	// Bytes is -1 when Docker does not know it.
	Bytes int64
	// Containers is how many mount it; -1 when Docker does not know it.
	Containers int64
}

// VolumeSizes measures all volumes, which reads every directory in them: it may take minutes.
func (c *Client) VolumeSizes(ctx context.Context) ([]VolumeSize, error) {
	var doc sizesBody
	// verbose is of API 1.52, which has the list only with it; older ones ignore it.
	_, err := c.call(ctx, c.within(sizesTimeout), request{op: "measure volumes", method: http.MethodGet, path: "/system/df",
		query: url.Values{"type": {"volume"}, "verbose": {"1"}}}, maxList, &doc)
	if err != nil {
		return nil, err
	}
	return doc.sizes(), nil
}

type sizesBody struct {
	// Volumes is until API 1.51.
	Volumes []volumeBody
	// VolumeUsage is since 1.52. Its change log says VolumesUsage; the daemon's source and the API's document say VolumeUsage.
	VolumeUsage *struct{ Items []volumeBody }
}

func (b sizesBody) sizes() []VolumeSize {
	list := b.Volumes
	if b.VolumeUsage != nil {
		list = b.VolumeUsage.Items
	}
	out := make([]VolumeSize, 0, len(list))
	for _, v := range list {
		s := VolumeSize{Name: v.Name, Labels: v.Labels, Bytes: -1, Containers: -1}
		if v.UsageData != nil {
			s.Bytes, s.Containers = v.UsageData.Size, v.UsageData.RefCount
		}
		out = append(out, s)
	}
	return out
}
