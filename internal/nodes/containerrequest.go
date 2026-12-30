package nodes

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

// The limits of a request, as docs/openapi.yml has them.
const (
	minContainerMemory = 16
	maxContainerMemory = 1 << 20
	maxEntries         = 1000 // of a list of words, or of variables
	maxGroups          = 64
	maxMounts          = 64 // of each kind
	maxPath            = 4096
	maxStopTimeout     = 300
	defaultStopTimeout = 10
	maxRetries         = 1000
)

// ownVolumes is what the Docker names of the volumes and containers that are made here begin with.
const ownVolumes = "nodes-"

var (
	volumeName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)
	userName   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

// validRequest checks a request. What it says never has the value of a secret in it, nor what could be one that is in the
// wrong place: it names the field, or the variable.
func validRequest(r apigen.ContainerRequest) error {
	switch {
	case !printable(r.Consumer, 128):
		return Invalid("consumer is not 1 to 128 printable characters")
	case r.Project != "" && !slugName.MatchString(r.Project):
		return Invalid("project is not of the form %s", slugName)
	case r.Component != "" && !slugName.MatchString(r.Component):
		return Invalid("component is not of the form %s", slugName)
	case r.Reference != "" && !printable(r.Reference, 200):
		return Invalid("reference is not at most 200 printable characters")
	case !printable(r.Image, 512) || strings.Contains(r.Image, " ") || strings.HasPrefix(r.Image, "-"):
		return Invalid("image is not 1 to 512 printable characters without spaces")
	case r.WorkingDirectory != "" && !absolute(r.WorkingDirectory):
		return Invalid("workingDirectory is no absolute path of at most %d bytes", maxPath)
	case len(r.Entrypoint) > maxEntries || len(r.Command) > maxEntries:
		return Invalid("entrypoint or command has more than %d words", maxEntries)
	case hasNUL(r.Entrypoint) || hasNUL(r.Command):
		return Invalid("entrypoint or command has a NUL character")
	case r.SharedMemoryMb != nil && (*r.SharedMemoryMb < 1 || *r.SharedMemoryMb > maxContainerMemory):
		return Invalid("sharedMemoryMb is %d, not 1 to %d", *r.SharedMemoryMb, maxContainerMemory)
	case r.StopTimeoutSeconds != nil && (*r.StopTimeoutSeconds < 0 || *r.StopTimeoutSeconds > maxStopTimeout):
		return Invalid("stopTimeoutSeconds is %d, not 0 to %d", *r.StopTimeoutSeconds, maxStopTimeout)
	case r.Network != "" && (len(r.Network) > 128 || !dockerName.MatchString(r.Network)):
		return Invalid("network is not the name of a Docker network")
	case r.Network == "host" || r.Network == "none" || r.Network == "container":
		return Invalid("the network %s is not possible: it is no network of the node", r.Network)
	}
	for _, check := range []func(apigen.ContainerRequest) error{validMemoryMb, validUser, validVariables, validDevices, validRestart, validBuilds, validMounts, validSwap} {
		if err := check(r); err != nil {
			return err
		}
	}
	return nil
}

func validMemoryMb(r apigen.ContainerRequest) error {
	if r.MemoryMb < minContainerMemory || r.MemoryMb > maxContainerMemory {
		return Invalid("memoryMb is %d, not %d to %d", r.MemoryMb, minContainerMemory, maxContainerMemory)
	}
	return nil
}

func validUser(r apigen.ContainerRequest) error {
	if r.User != "" {
		user, group, both := strings.Cut(r.User, ":")
		if len(r.User) > 128 || !userName.MatchString(user) || both && !userName.MatchString(group) {
			return Invalid("user is no name or number, nor two with a colon")
		}
	}
	if len(r.Groups) > maxGroups {
		return Invalid("%d groups, more than %d", len(r.Groups), maxGroups)
	}
	for _, g := range r.Groups {
		if len(g) > 128 || !userName.MatchString(g) {
			return Invalid("one of groups is no name or number")
		}
	}
	return nil
}

func validVariables(r apigen.ContainerRequest) error {
	if len(r.Environment) > maxEntries || len(r.Secrets) > maxEntries {
		return Invalid("environment or secrets has more than %d variables", maxEntries)
	}
	for name, value := range r.Environment {
		if !variable(name) {
			return Invalid("a name in environment is not 1 to 256 printable characters without a space, = or comma")
		}
		if strings.ContainsRune(value, 0) {
			return Invalid("the variable %s has a NUL character", name)
		}
	}
	for name, value := range r.Secrets {
		if !variable(name) { // not shown: somebody may have mixed up name and value
			return Invalid("a name in secrets is not 1 to 256 printable characters without a space, = or comma")
		}
		if strings.ContainsRune(value, 0) {
			return Invalid("the secret variable %s has a NUL character", name)
		}
		if _, twice := r.Environment[name]; twice {
			return Invalid("the variable %s is in environment and in secrets", name)
		}
	}
	if l := r.RegistryLogin; l != nil && (l.Username == "" || l.Password == "" || len(l.Username) > 1024 || strings.ContainsRune(l.Username+l.Password, 0)) {
		return Invalid("registryLogin needs a username of at most 1024 characters and a password")
	}
	return nil
}

func variable(name string) bool { return printable(name, 256) && !strings.ContainsAny(name, " =,") }

func validDevices(r apigen.ContainerRequest) error {
	seen := map[apigen.ContainerDevice]bool{}
	for _, d := range r.Devices {
		if d.IsZero() || seen[d] {
			return Invalid("devices has %s twice, or one without a name", d)
		}
		seen[d] = true
	}
	return nil
}

func validRestart(r apigen.ContainerRequest) error {
	if r.Restart == nil {
		return nil
	}
	retries := r.Restart.MaximumRetries
	switch {
	case r.Restart.Policy.IsZero():
		return Invalid("restart has no policy")
	case retries != nil && (*retries < 0 || *retries > maxRetries):
		return Invalid("restart.maximumRetries is %d, not 0 to %d", *retries, maxRetries)
	case retries != nil && *retries > 0 && r.Restart.Policy != apigen.ContainerRestartPolicyOnFailure:
		return Invalid("restart.maximumRetries is only for on-failure")
	}
	return nil
}

// validBuilds refuses what would give a container for image builds more than a rootless BuildKit needs.
func validBuilds(r apigen.ContainerRequest) error {
	if !is(r.ImageBuilds) {
		if is(r.ProcessSandbox) {
			return Invalid("processSandbox is only for imageBuilds")
		}
		return nil
	}
	user, group, both := strings.Cut(r.User, ":")
	uid, err := strconv.ParseUint(user, 10, 31)
	switch {
	case err != nil || uid == 0:
		return Invalid("imageBuilds needs a numeric user that is not 0")
	case both && group != user:
		return Invalid("imageBuilds makes the group the same number as the user: leave it out")
	case !is(r.DropCapabilities):
		return Invalid("imageBuilds needs dropCapabilities")
	case is(r.NoNewPrivileges):
		return Invalid("imageBuilds does not work with noNewPrivileges")
	}
	return nil
}

// validSwap leaves the rest to the node: whether it has any swap changes with time.
func validSwap(r apigen.ContainerRequest) error {
	if r.SwapMb != nil && (*r.SwapMb < 0 || *r.SwapMb > maxContainerMemory) {
		return Invalid("swapMb is %d, not 0 to %d", *r.SwapMb, maxContainerMemory)
	}
	return nil
}

func validMounts(r apigen.ContainerRequest) error {
	if len(r.Volumes) > maxMounts || len(r.SharedVolumes) > maxMounts || len(r.Directories) > maxMounts || len(r.Tmpfs) > maxMounts {
		return Invalid("volumes, sharedVolumes, directories or tmpfs has more than %d entries", maxMounts)
	}
	seen := map[string]bool{}
	at := func(what, p string) error {
		switch {
		case !shortest(p):
			return Invalid("the path of %s is not absolute and in its shortest form, or it is /", what)
		case seen[p]:
			return Invalid("something else is mounted at the path of %s too", what)
		}
		seen[p] = true
		return nil
	}
	mount := func(m apigen.ContainerMount) error {
		if m.Subpath != "" && !within(m.Subpath) {
			return Invalid("the subpath of the volume %s is not relative and in its shortest form", m.Name)
		}
		return at("the volume "+m.Name, m.Path)
	}
	for _, m := range r.Volumes {
		if !volumeName.MatchString(m.Name) {
			return Invalid("the name of a volume is not of the form %s", volumeName)
		}
		if err := mount(m); err != nil {
			return err
		}
	}
	for _, m := range r.SharedVolumes {
		if !dockerName.MatchString(m.Name) {
			return Invalid("the name of a shared volume is not of the form %s", dockerName)
		}
		if strings.HasPrefix(m.Name, ownVolumes) {
			return Invalid("the shared volume %s has a name that begins with %s: that is another container's own", m.Name, ownVolumes)
		}
		if err := mount(m); err != nil {
			return err
		}
	}
	for i, d := range r.Directories {
		what := fmt.Sprintf("directories[%d]", i)
		switch {
		case (d.Name != "") == (d.Source != ""):
			return Invalid("%s must have either name or source, not both", what)
		case d.Name != "":
			if r.Component == "" {
				return Invalid("component is required when directories use name")
			}
			if !dirName.MatchString(d.Name) {
				return Invalid("the name of %s is not of the form %s", what, dirName)
			}
		case !shortest(d.Source):
			return Invalid("the source of %s is not absolute and in its shortest form, or it is /", what)
		}
		if err := at(what, d.Path); err != nil {
			return err
		}
	}
	for i, m := range r.Tmpfs {
		what := fmt.Sprintf("tmpfs[%d]", i)
		if err := at(what, m.Path); err != nil {
			return err
		}
		if m.Path == "/dev/shm" {
			return Invalid("the path of %s is /dev/shm, which is there already: sharedMemoryMb is its size", what)
		}
		for _, system := range []string{"/proc", "/sys", "/dev"} {
			if m.Path == system || strings.HasPrefix(m.Path, system+"/") {
				return Invalid("the path of %s is in %s, which the system fills itself", what, system)
			}
		}
		if m.SizeMb < 1 || m.SizeMb > r.MemoryMb {
			return Invalid("the sizeMb of %s is %d, not 1 to %d, the memoryMb: what is in it counts as memory of the container", what, m.SizeMb, r.MemoryMb)
		}
	}
	return nil
}

// containerDirectoryAccess enforces project ownership and /srv layout rules for containers.
// Source-based entries stay locked to the calling service's project (with optional bare /srv/<project> refusal),
// except for qits-orchestrator-goservice which may mount /srv/<project>/<component>/<name> across all projects for backup and restore.
// Name-based managed entries match Swarm service directory rules: ordinary project callers are locked to their
// own project (defaulting to callerProject), while cross-project callers (qits-deployments, qits-orchestrator, or admins) must name project.
func (n *Nodes) containerDirectoryAccess(r *apigen.ContainerRequest, callerProject, callerService string) error {
	isOrchestrator := n.Orchestrator != "" && callerService == n.Orchestrator
	crossProject := callerService == "" || (n.Core.Owner != "" && callerService == n.Core.Owner) || isOrchestrator
	if !crossProject && r.Project != "" && (callerProject == "" || r.Project != callerProject) {
		return refusal("directory-refused", "project %q is not allowed: a service of the project %q may only request directories for its own project", r.Project, callerProject)
	}
	if len(r.Directories) == 0 {
		return nil
	}
	hasSource, hasManaged := false, false
	for _, d := range r.Directories {
		if d.Source != "" {
			hasSource = true
		}
		if d.Name != "" {
			hasManaged = true
		}
	}
	if hasSource {
		if isOrchestrator {
			if err := mayMountOrchestrator(*r); err != nil {
				return err
			}
		} else if err := mayMount(callerProject, n.RefuseProjectRootMount, *r); err != nil {
			return err
		}
	}
	if hasManaged {
		project := r.Project
		if !crossProject {
			if project == "" {
				if callerProject == "" {
					return refusal("directory-refused", "the caller's token names no project, and a directory has to be in /srv/<project>/<component>/<name>")
				}
				if !slugName.MatchString(callerProject) {
					return refusal("directory-refused", "the project %q of the caller's token is not a valid project slug", callerProject)
				}
				project = callerProject
			}
		} else if project == "" {
			return Invalid("project is required when directories use name")
		}
		r.Project = project
	}
	return nil
}

// mayMountOrchestrator allows qits-orchestrator-goservice to mount /srv/<project>/<component>/<name> (or below it)
// across all projects for backup and restore, refusing /srv, /srv/<project>, /srv/<project>/<component>, and non-/srv paths.
func mayMountOrchestrator(r apigen.ContainerRequest) error {
	for _, d := range r.Directories {
		if d.Source == "" {
			continue
		}
		rest, ok := strings.CutPrefix(d.Source, "/srv/")
		if !ok {
			return refusal("directory-refused", "the directory %q is not allowed: qits-orchestrator may only mount under /srv/<project>/<component>/<name>", d.Source)
		}
		parts := strings.Split(rest, "/")
		if len(parts) < 3 || !slugName.MatchString(parts[0]) || !slugName.MatchString(parts[1]) || !dirName.MatchString(parts[2]) {
			return refusal("directory-refused", "the directory %q is not allowed: qits-orchestrator may only mount /srv/<project>/<component>/<name> or below it", d.Source)
		}
	}
	return nil
}

// mayMount refuses source-based directories that are not of the caller's project. project is what its token says, "" for none: only a
// service has one. When refuseProjectRoot is true, mounting bare /srv/<project> itself is also refused (nodes-158).
func mayMount(project string, refuseProjectRoot bool, r apigen.ContainerRequest) error {
	if project == "" {
		return refusal("directory-refused", "the caller's token names no project, and a directory has to be in /srv/<project>")
	}
	if project == "." || project == ".." || strings.ContainsAny(project, "/\x00") {
		return refusal("directory-refused", "the project %q of the caller's token is no name of a directory", project)
	}
	root := "/srv/" + project
	for _, d := range r.Directories {
		if d.Source == "" {
			continue
		}
		if refuseProjectRoot && d.Source == root {
			return refusal("directory-refused", "the directory %q is not allowed: mount a subdirectory below %s/", d.Source, root)
		}
		if d.Source != root && !strings.HasPrefix(d.Source, root+"/") {
			return refusal("directory-refused", "the directory %q is not allowed: a service of the project %s may mount %s and what is below it", d.Source, project, root)
		}
	}
	return nil
}

// shortest reports whether p is absolute, in its shortest form, and not /.
func shortest(p string) bool { return absolute(p) && path.Clean(p) == p && p != "/" }

func absolute(p string) bool {
	return strings.HasPrefix(p, "/") && len(p) <= maxPath && !strings.ContainsRune(p, 0)
}

// within reports whether p stays inside the directory that it begins in.
func within(p string) bool {
	return len(p) <= maxPath && !strings.ContainsRune(p, 0) && path.Clean(p) == p && !path.IsAbs(p) && p != "." && p != ".." && !strings.HasPrefix(p, "../")
}

func hasNUL(words []string) bool { return strings.ContainsRune(strings.Join(words, ""), 0) }

func is(b *bool) bool { return b != nil && *b }
