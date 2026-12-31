// Package managed inspects Docker on the node and reports the images, volumes, Swarm configs
// and Swarm secrets that belong to the platform, excluding everything foreign. Secrets carry only
// their names.
package managed

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	labelID           = "qits.nodes.id"
	labelMirror       = "qits.nodes.mirror"
	labelMirrorData   = "qits.nodes.mirror.data"
	labelMirrorUntil  = "qits.nodes.mirror.until"
	labelMirrorClaim  = "qits.nodes.mirror.claim"
	labelRunnerMirror = "qits.system.runner.mirror"
	labelRelay        = "qits.nodes.relay"
	labelBackupStore  = "qits.nodes.backup-store"
	labelTerminal     = "qits.nodes.terminal"
	labelApplication  = "qits.platform.deployments.application"

	lookEvery  = containers.LookEvery
	lookPause  = 5 * time.Second
	lookSettle = 500 * time.Millisecond
	sizesEvery = 15 * time.Minute
)

// eventTypes and eventActions restrict the Docker event subscription to lifecycle
// changes that can affect managed inventory. Omitting Actions causes every container
// health check to emit exec_create, exec_start, and exec_die (and health_status).
var (
	eventTypes   = []string{"container", "image", "volume", "service", "config", "secret"}
	eventActions = []string{
		// container
		"create", "start", "stop", "die", "destroy", "rename",
		// image
		"pull", "tag", "untag", "delete", "import", "load",
		// volume (create, destroy covered above)
		// swarm service, config, secret (create covered above)
		"update", "remove",
	}
)

// Host is what the loop uses from containers.Process.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	Changed()
}

// Options configure the managed inventory loop; the zero value uses the local Docker socket.
type Options struct {
	Docker *engine.Client
	Tick   time.Duration
	// Pause is the minimum interval between consecutive inventory looks. Defaults to lookPause.
	Pause time.Duration
	Sleep func(ctx context.Context, d time.Duration) bool
}

// New constructs a containers.Managed loop for containers.Join.
func New(o Options) func(*containers.Process) containers.Managed {
	return func(p *containers.Process) containers.Managed { return newLoop(p, o) }
}

// Loop collects the platform-owned Docker inventory on this node.
type Loop struct {
	o      Options
	host   Host
	log    *slog.Logger
	docker *engine.Client
	wake   chan struct{}

	mu       sync.Mutex
	list     *control.WantedList
	report   *control.ReportedManaged
	ours     map[string]bool // untagged image IDs remembered as platform-owned
	sizes    map[string]int64
	sizedAt  time.Time
	lookedAt time.Time
	asked    bool
	askedAt  time.Time
}

func newLoop(h Host, o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.Sleep == nil {
		o.Sleep = agent.Wait
	}
	o.Tick = cmp.Or(o.Tick, time.Second)
	if o.Pause <= 0 {
		o.Pause = lookPause
	}
	return &Loop{
		o:      o,
		host:   h,
		log:    h.Log(),
		docker: o.Docker,
		wake:   make(chan struct{}, 1),
		ours:   map[string]bool{},
		sizes:  map[string]int64{},
	}
}

func (l *Loop) settle() time.Duration {
	return min(l.o.Pause, lookSettle)
}

// nextLookLocked returns when the next look is due, or immediate=true before the first look. Without a wanted list there is
// none: only that names the prefixes of the platform's images, and a look without them would report a part of the images as all.
// Caller must hold l.mu.
func (l *Loop) nextLookLocked() (at time.Time, immediate bool) {
	if l.list == nil {
		return l.host.Now().Add(lookEvery), false
	}
	if l.lookedAt.IsZero() {
		return time.Time{}, true
	}
	periodic := l.lookedAt.Add(lookEvery)
	if !l.asked {
		return periodic, false
	}
	due := l.lookedAt.Add(l.o.Pause)
	if settle := l.askedAt.Add(l.settle()); settle.After(due) {
		due = settle
	}
	if periodic.Before(due) {
		due = periodic
	}
	return due, false
}

// Run watches Docker and refreshes the managed inventory until ctx ends.
func (l *Loop) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { l.follow(ctx) })

	tick := time.NewTicker(l.o.Tick)
	defer tick.Stop()

	timer := time.NewTimer(0)
	timer.Stop()
	defer timer.Stop()

	for {
		if ctx.Err() != nil {
			return nil
		}
		now := l.host.Now()
		l.mu.Lock()
		dueAt, immediate := l.nextLookLocked()
		runNow := immediate || !now.Before(dueAt)
		if runNow {
			l.asked = false
			l.askedAt = time.Time{}
		}
		l.mu.Unlock()

		if runNow {
			l.look(ctx)
			continue
		}

		timer.Reset(dueAt.Sub(now))
		select {
		case <-ctx.Done():
			return nil
		case <-l.wake:
			timer.Stop()
		case <-timer.C:
		case <-tick.C:
			timer.Stop()
		}
	}
}

func (l *Loop) follow(ctx context.Context) {
	for ctx.Err() == nil {
		stream, err := l.docker.Events(ctx, engine.EventFilter{
			Types:   eventTypes,
			Actions: eventActions,
			Since:   l.host.Now().Add(-5 * time.Second),
		})
		if err != nil {
			if !l.o.Sleep(ctx, time.Second) {
				return
			}
			continue
		}
		for {
			if _, err := stream.Next(); err != nil {
				break
			}
			l.ask()
		}
		stream.Close()
		if !l.o.Sleep(ctx, time.Second) {
			return
		}
	}
}

// Take receives the latest wanted list and triggers a fresh look.
func (l *Loop) Take(list *control.WantedList) {
	l.mu.Lock()
	l.list = list
	l.mu.Unlock()
	l.ask()
}

// Add writes the last collected managed inventory into r.
func (l *Loop) Add(r *control.ContainersReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.report == nil {
		return
	}
	cp := *l.report
	r.Managed = &cp
}

func (l *Loop) ask() {
	now := l.host.Now()
	l.mu.Lock()
	wake := !l.asked
	if wake {
		l.asked = true
		l.askedAt = now
	}
	l.mu.Unlock()
	if wake {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}
}

func (l *Loop) lookFailed(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := l.host.Now()
	l.mu.Lock()
	l.lookedAt = now
	if !l.asked {
		l.asked = true
		l.askedAt = now
	}
	l.mu.Unlock()
}

func (l *Loop) look(ctx context.Context) {
	l.mu.Lock()
	list := l.list
	now := l.host.Now()
	needSizes := l.sizedAt.IsZero() || now.Sub(l.sizedAt) >= sizesEvery
	prevOurs := maps.Clone(l.ours)
	sizes := maps.Clone(l.sizes)
	l.mu.Unlock()

	info, err := l.docker.Info(ctx)
	if err != nil {
		l.lookFailed(ctx)
		return
	}
	allContainers, err := l.docker.Containers(ctx)
	if err != nil {
		l.lookFailed(ctx)
		return
	}
	allImages, err := l.docker.Images(ctx)
	if err != nil {
		l.lookFailed(ctx)
		return
	}
	allVolumes, err := l.docker.Volumes(ctx)
	if err != nil {
		l.lookFailed(ctx)
		return
	}
	if needSizes {
		if measured, err := l.docker.VolumeSizes(ctx); err == nil {
			sizes = map[string]int64{}
			for _, vs := range measured {
				if vs.Bytes >= 0 {
					sizes[vs.Name] = vs.Bytes
				}
			}
			l.mu.Lock()
			l.sizes = maps.Clone(sizes)
			l.sizedAt = now
			l.mu.Unlock()
		}
	}

	var (
		allServices []engine.Service
		allConfigs  []engine.Config
		allSecrets  []engine.Secret
	)
	isManager := info.SwarmRole() == "manager" && info.Swarm.Cluster.ID != ""
	if isManager {
		if s, err := l.docker.Services(ctx); err == nil {
			allServices = s
		}
		if c, err := l.docker.Configs(ctx); err == nil {
			allConfigs = c
		}
		if sec, err := l.docker.Secrets(ctx); err == nil {
			allSecrets = sec
		}
	}

	// 1. Identify platform Swarm services (manager only).
	platformSvcByID := map[string]engine.Service{}
	platformSvcByName := map[string]engine.Service{}
	var platformSvcImages []string
	svcVolumeUsers := map[string]map[string]bool{}
	svcConfigUsersByID := map[string]map[string]bool{}
	svcConfigUsersByName := map[string]map[string]bool{}
	svcSecretIDs := map[string]bool{}
	svcSecretNames := map[string]bool{}

	for _, s := range allServices {
		if !isPlatformService(s) {
			continue
		}
		platformSvcByID[s.ID] = s
		platformSvcByName[s.Name] = s
		if s.Image != "" {
			platformSvcImages = append(platformSvcImages, s.Image)
		}
		for _, vn := range s.Spec.VolumeNames() {
			addSet(svcVolumeUsers, vn, s.Name)
		}
		for _, cid := range s.Spec.ConfigIDs() {
			addSet(svcConfigUsersByID, cid, s.Name)
		}
		for _, cname := range s.Spec.ConfigNames() {
			addSet(svcConfigUsersByName, cname, s.Name)
		}
		for _, sid := range s.Spec.SecretIDs() {
			svcSecretIDs[sid] = true
		}
		for _, sname := range s.Spec.SecretNames() {
			svcSecretNames[sname] = true
		}
	}

	var prefixes []string
	if list != nil && list.Cleanup != nil {
		prefixes = list.Cleanup.ImagePrefixes
	}

	// 2. Identify platform containers on this node (excluding ephemeral terminal helpers).
	var platformContainers []engine.Container
	for _, c := range allContainers {
		if c.Labels[labelTerminal] != "" {
			continue
		}
		if isPlatformContainer(c, isManager, platformSvcByID, platformSvcByName, prefixes) {
			platformContainers = append(platformContainers, c)
		}
	}

	// Inspect platform containers to read their mounted volumes.
	volUsedBy := map[string]map[string]bool{}
	volKindFromMount := map[string]string{}
	for _, c := range platformContainers {
		d, err := l.docker.Inspect(ctx, c.ID)
		if err != nil {
			continue
		}
		cname := containerDisplayName(c, d)
		kind := containerVolumeKind(c)
		for _, m := range d.Mounts {
			if m.Type != "volume" || m.Name == "" {
				continue
			}
			addSet(volUsedBy, m.Name, cname)
			if _, ok := volKindFromMount[m.Name]; !ok {
				volKindFromMount[m.Name] = kind
			}
		}
	}
	for vname, svcs := range svcVolumeUsers {
		for sname := range svcs {
			addSet(volUsedBy, vname, sname)
		}
	}

	// 3. Build Images (platform only).
	nextOurs := map[string]bool{}
	for _, img := range allImages {
		names := img.Names()
		if len(names) == 0 && prevOurs[img.ID] || len(names) > 0 && hasPrefix(names, prefixes) {
			nextOurs[img.ID] = true
		}
	}
	imgContainerCount := map[string]int32{}
	for _, c := range platformContainers {
		matched := false
		for _, img := range allImages {
			if c.ImageID != "" && img.ID == c.ImageID {
				imgContainerCount[img.ID]++
				matched = true
				break
			}
		}
		if !matched && c.Image != "" {
			for _, img := range allImages {
				if imageMatchesRef(img, c.Image) {
					imgContainerCount[img.ID]++
					break
				}
			}
		}
	}
	imgUsedBySvc := map[string]bool{}
	for _, ref := range platformSvcImages {
		for _, img := range allImages {
			if imageMatchesRef(img, ref) {
				imgUsedBySvc[img.ID] = true
			}
		}
	}

	images := make([]control.ManagedImage, 0)
	for _, img := range allImages {
		count := imgContainerCount[img.ID]
		if count == 0 && !imgUsedBySvc[img.ID] && !nextOurs[img.ID] {
			continue // foreign image
		}
		repo, tag := imageRepoTag(img)
		var digest *string
		if d := imageDigest(img); d != "" {
			digest = &d
		}
		var createdAt *time.Time
		if !img.Created.IsZero() {
			t := img.Created.UTC()
			createdAt = &t
		}
		images = append(images, control.ManagedImage{
			ID:         img.ID,
			Repository: repo,
			Tag:        tag,
			Digest:     digest,
			Tags:       namesWith(img, false),
			Digests:    namesWith(img, true),
			SizeBytes:  max(img.Size, 0),
			CreatedAt:  createdAt,
			Containers: count,
		})
	}
	slices.SortFunc(images, func(a, b control.ManagedImage) int {
		return cmp.Or(strings.Compare(a.Repository, b.Repository), strings.Compare(a.Tag, b.Tag), strings.Compare(a.ID, b.ID))
	})

	// 4. Build Volumes (platform only).
	wantedShared := map[string]bool{}
	if list != nil {
		for _, wc := range list.Containers {
			for _, sm := range wc.Spec.SharedVolumes {
				wantedShared[sm.DockerName] = true
			}
		}
	}
	volumes := make([]control.ManagedVolume, 0)
	for _, v := range allVolumes {
		kind, ok := classifyVolume(v, wantedShared, svcVolumeUsers, volKindFromMount)
		if !ok {
			continue // foreign volume
		}
		usedBy := sortedKeys(volUsedBy[v.Name])
		var sizeBytes *int64
		if sz, ok := sizes[v.Name]; ok && sz >= 0 {
			s := sz
			sizeBytes = &s
		}
		volumes = append(volumes, control.ManagedVolume{
			Name:       v.Name,
			Driver:     v.Driver,
			Mountpoint: v.Mountpoint,
			SizeBytes:  sizeBytes,
			Unused:     len(usedBy) == 0,
			Kind:       kind,
			UsedBy:     usedBy,
		})
	}
	slices.SortFunc(volumes, func(a, b control.ManagedVolume) int { return strings.Compare(a.Name, b.Name) })

	// 5. Build Configs (platform only, manager only, never Data).
	configs := make([]control.ManagedConfig, 0)
	if isManager {
		for _, cfg := range allConfigs {
			usedSet := map[string]bool{}
			for name := range svcConfigUsersByID[cfg.ID] {
				usedSet[name] = true
			}
			for name := range svcConfigUsersByName[cfg.Name] {
				usedSet[name] = true
			}
			if cfg.Labels[labelID] == "" && len(usedSet) == 0 {
				continue // foreign config
			}
			var createdAt, updatedAt *time.Time
			if !cfg.CreatedAt.IsZero() {
				t := cfg.CreatedAt.UTC()
				createdAt = &t
			}
			if !cfg.UpdatedAt.IsZero() {
				t := cfg.UpdatedAt.UTC()
				updatedAt = &t
			}
			configs = append(configs, control.ManagedConfig{
				ID:        cfg.ID,
				Name:      cfg.Name,
				CreatedAt: createdAt,
				UpdatedAt: updatedAt,
				UsedBy:    sortedKeys(usedSet),
			})
		}
		slices.SortFunc(configs, func(a, b control.ManagedConfig) int { return strings.Compare(a.Name, b.Name) })
	}

	// 6. Build Secrets (platform only, manager only, ONLY name!).
	secrets := make([]control.ManagedSecret, 0)
	if isManager {
		seen := map[string]bool{}
		for _, sec := range allSecrets {
			if sec.Labels[labelID] == "" && !svcSecretIDs[sec.ID] && !svcSecretNames[sec.Name] {
				continue // foreign secret
			}
			if sec.Name == "" || seen[sec.Name] {
				continue
			}
			seen[sec.Name] = true
			secrets = append(secrets, control.ManagedSecret{Name: sec.Name})
		}
		slices.SortFunc(secrets, func(a, b control.ManagedSecret) int { return strings.Compare(a.Name, b.Name) })
	}

	next := &control.ReportedManaged{
		Images:  images,
		Volumes: volumes,
		Configs: configs,
		Secrets: secrets,
	}

	l.mu.Lock()
	if l.report != nil {
		next.LookedAt = l.report.LookedAt
	}
	changed := !reflect.DeepEqual(l.report, next)
	at := now.UTC()
	next.LookedAt = &at // alone it is no change: it goes with the next regular report
	l.report = next
	l.ours = nextOurs
	l.lookedAt = l.host.Now()
	l.mu.Unlock()
	if changed {
		l.host.Changed()
	}
}

func isPlatformService(s engine.Service) bool {
	return s.Labels[labelID] != "" || s.Labels[labelApplication] != ""
}

func isPlatformContainer(c engine.Container, isManager bool, svcByID, svcByName map[string]engine.Service, prefixes []string) bool {
	if c.Labels[labelID] != "" || c.Labels[labelMirror] != "" || c.Labels[labelRunnerMirror] != "" || c.Labels[labelRelay] != "" || c.Labels[labelBackupStore] != "" {
		return true
	}
	if c.Labels[engine.LabelTaskID] != "" {
		if c.Labels[labelApplication] != "" {
			return true
		}
		if isManager {
			if _, ok := svcByID[c.Labels[engine.LabelServiceID]]; ok {
				return true
			}
			if _, ok := svcByName[c.Labels[engine.LabelServiceName]]; ok {
				return true
			}
			return false
		}
		// On a Swarm worker, we cannot list services; recognise platform tasks by platform image prefix.
		if c.Image != "" && hasPrefix([]string{c.Image}, prefixes) {
			return true
		}
	}
	return false
}

func containerDisplayName(c engine.Container, d engine.Details) string {
	if d.Name != "" {
		return d.Name
	}
	if len(c.Names) > 0 {
		return c.Names[0]
	}
	return c.ID
}

func containerVolumeKind(c engine.Container) string {
	switch {
	case c.Labels[labelMirror] != "" || c.Labels[labelRunnerMirror] != "":
		return control.ManagedVolumeMirror
	case c.Labels[engine.LabelTaskID] != "":
		return control.ManagedVolumeService
	default:
		return control.ManagedVolumeContainer
	}
}

func classifyVolume(v engine.Volume, wantedShared map[string]bool, svcVolumeUsers map[string]map[string]bool, mountedKind map[string]string) (string, bool) {
	if v.Labels[labelMirrorData] != "" || v.Labels[labelMirrorUntil] != "" || v.Labels[labelMirrorClaim] != "" ||
		strings.HasPrefix(v.Name, "qits-system-runner-mirror-") || strings.HasPrefix(v.Name, "qits-system-runner-node-git-") {
		return control.ManagedVolumeMirror, true
	}
	if wantedShared[v.Name] {
		return control.ManagedVolumeShared, true
	}
	if len(svcVolumeUsers[v.Name]) > 0 {
		return control.ManagedVolumeService, true
	}
	if v.Labels[labelID] != "" {
		if !strings.HasPrefix(v.Name, "nodes-") {
			return control.ManagedVolumeShared, true
		}
		return control.ManagedVolumeContainer, true
	}
	if kind, ok := mountedKind[v.Name]; ok {
		return kind, true
	}
	return "", false
}

func hasPrefix(names, prefixes []string) bool {
	if len(prefixes) == 0 || len(names) == 0 {
		return false
	}
	for _, name := range names {
		for _, p := range prefixes {
			if p != "" && strings.HasPrefix(name, p) {
				return true
			}
		}
	}
	return false
}

func imageMatchesRef(img engine.ListedImage, ref string) bool {
	if ref == "" {
		return false
	}
	if img.ID == ref || strings.TrimPrefix(img.ID, "sha256:") == strings.TrimPrefix(ref, "sha256:") {
		return true
	}
	want, wantErr := engine.ParseReference(ref)
	for _, n := range img.Names() {
		if n == ref {
			return true
		}
		if wantErr == nil {
			if parsed, err := engine.ParseReference(n); err == nil {
				if want.Digest != "" && parsed.Digest == want.Digest {
					return true
				}
				if want.Tag != "" && parsed.Tag == want.Tag && want.Familiar() == parsed.Familiar() {
					return true
				}
			}
		}
	}
	return false
}

func imageRepoTag(img engine.ListedImage) (repo, tag string) {
	if len(img.RepoTags) > 0 {
		if ref, err := engine.ParseReference(img.RepoTags[0]); err == nil {
			return ref.Repository, ref.Tag
		}
		if r, t, ok := strings.Cut(img.RepoTags[0], ":"); ok {
			return r, t
		}
		return img.RepoTags[0], "<none>"
	}
	if len(img.RepoDigests) > 0 {
		if r, _, ok := strings.Cut(img.RepoDigests[0], "@"); ok {
			return r, "<none>"
		}
	}
	return "<none>", "<none>"
}

func imageDigest(img engine.ListedImage) string {
	for _, d := range img.RepoDigests {
		if _, digest, ok := strings.Cut(d, "@"); ok && digest != "" {
			return digest
		}
	}
	return ""
}

func addSet(m map[string]map[string]bool, key, val string) {
	if m[key] == nil {
		m[key] = map[string]bool{}
	}
	m[key][val] = true
}

// namesWith are all names of an image with a digest, or with a tag. The containerd store has a name that was pulled by its digest among the tags.
func namesWith(img engine.ListedImage, digest bool) []string {
	names := slices.DeleteFunc(img.Names(), func(name string) bool { return strings.Contains(name, "@") != digest })
	slices.Sort(names)
	return slices.Compact(names)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
