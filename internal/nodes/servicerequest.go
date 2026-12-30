package nodes

import (
	"maps"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

// The limits of a request for a service, as docs/openapi.yml has them. Those of its words and variables are those of containers.
const (
	minServiceMemory  = 4
	maxReplicas       = 1000
	maxDeployment     = 200
	maxAliases        = 64
	maxServers        = 8
	maxPorts          = 100
	maxSecretContent  = 500 << 10 // Docker's own
	maxSeconds        = 3600
	maxSubnet         = 18
	defaultSecretMode = 0o444
	defaultGrace      = 10
	defaultTimeout    = 180
	defaultMonitor    = 5 // what follows are Docker's
	defaultInterval   = 30
	defaultCheck      = 30
	defaultRetries    = 3
)

// ownLabels is what the labels of this network begin with. A task with one would look like a container of ours.
const ownLabels = "qits.nodes."

var (
	// Docker takes a dot in the names of other things, and none in that of a service.
	serviceName    = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_-]{0,61}[a-zA-Z0-9])?$`)
	secretName     = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_.-]{0,62}[a-zA-Z0-9])?$`)
	capabilityName = regexp.MustCompile(`^[A-Z][A-Z_]{0,63}$`)
	slugName       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	dirName        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
)

// validService checks a request. As validRequest, it names the field and never shows a value.
func validService(r apigen.ServiceRequest) error {
	switch {
	case !printable(r.Consumer, 128):
		return Invalid("consumer is not 1 to 128 printable characters")
	case r.Swarm == "":
		return Invalid("swarm is missing: the id of the swarm, or a node that is a manager in it")
	case !serviceName.MatchString(r.Name):
		return Invalid("name is not of the form %s", serviceName)
	case !printable(r.Deployment, maxDeployment):
		return Invalid("deployment is not 1 to %d printable characters", maxDeployment)
	case r.MemoryMb != nil && (*r.MemoryMb < minServiceMemory || *r.MemoryMb > maxContainerMemory):
		return Invalid("memoryMb is %d, not %d to %d", *r.MemoryMb, minServiceMemory, maxContainerMemory)
	case r.Project != "" && !slugName.MatchString(r.Project):
		return Invalid("project is not of the form %s", slugName)
	case r.Component != "" && !slugName.MatchString(r.Component):
		return Invalid("component is not of the form %s", slugName)
	case len(r.Directories) > 0 && r.Component == "":
		return Invalid("component is required when directories are requested")
	}
	if err := validReplicas(r.Replicas); err != nil {
		return err
	}
	// What a container has too has the same rules. Its memory is one that passes, as a service has a limit of its own.
	if err := validRequest(apigen.ContainerRequest{Consumer: r.Consumer, Image: r.Image, MemoryMb: minContainerMemory, RegistryLogin: r.RegistryLogin,
		Entrypoint: r.Entrypoint, Command: r.Command, WorkingDirectory: r.WorkingDirectory, User: r.User, Groups: r.Groups,
		Environment: r.Environment, Secrets: r.Secrets}); err != nil {
		return err
	}
	for _, check := range []func(apigen.ServiceRequest) error{validLabels, validKernel, validNetworks, validDNS, validPorts, validServiceMounts, validSecretFiles,
		validHealth, validTimes, validVolatile} {
		if err := check(r); err != nil {
			return err
		}
	}
	return nil
}

func validReplicas(replicas *int32) error {
	switch {
	case replicas == nil: // not 0: that would stop the service
		return Invalid("replicas is missing")
	case *replicas < 0 || *replicas > maxReplicas:
		return Invalid("replicas is %d, not 0 to %d", *replicas, maxReplicas)
	}
	return nil
}

// words checks the names and values of a map.
func words(field string, m map[string]string) error {
	if len(m) > maxEntries {
		return Invalid("%s has more than %d entries", field, maxEntries)
	}
	for name, value := range m {
		if !variable(name) { // not shown: somebody may have mixed up name and value
			return Invalid("a name in %s is not 1 to 256 printable characters without a space, = or comma", field)
		}
		if strings.HasPrefix(name, ownLabels) {
			return Invalid("a name in %s begins with %s: those are set here", field, ownLabels)
		}
		if strings.ContainsRune(value, 0) {
			return Invalid("%s of %s has a NUL character", name, field)
		}
	}
	return nil
}

func validLabels(r apigen.ServiceRequest) error {
	if err := words("labels", r.Labels); err != nil {
		return err
	}
	return words("containerLabels", r.ContainerLabels)
}

func validKernel(r apigen.ServiceRequest) error {
	if len(r.Capabilities) > maxGroups || len(r.Sysctls) > maxGroups {
		return Invalid("capabilities or sysctls has more than %d entries", maxGroups)
	}
	for _, c := range r.Capabilities {
		if !capabilityName.MatchString(c) {
			return Invalid("one of capabilities is no name such as NET_ADMIN")
		}
	}
	return words("sysctls", r.Sysctls)
}

// network is a name that a service can be in a network by.
func network(name string) bool {
	return dockerName.MatchString(name) && name != "host" && name != "none"
}

func validNetworks(r apigen.ServiceRequest) error {
	if len(r.Networks) > maxMounts {
		return Invalid("networks has more than %d entries", maxMounts)
	}
	seen := map[string]bool{}
	for _, n := range r.Networks {
		if !network(n.Name) {
			return Invalid("the name of a network is not of the form %s, or it is host or none", dockerName)
		}
		if seen[n.Name] {
			return Invalid("the network %s is there twice", n.Name)
		}
		seen[n.Name] = true
		if len(n.Aliases) > maxAliases || slices.ContainsFunc(n.Aliases, func(a string) bool { return !dockerName.MatchString(a) }) {
			return Invalid("aliases of the network %s has more than %d entries, or one that is not of the form %s", n.Name, maxAliases, dockerName)
		}
		if n.Create == nil {
			continue
		}
		if s := n.Create.Subnet; s != "" {
			if subnet, err := netip.ParsePrefix(s); err != nil || len(s) > maxSubnet || !subnet.Addr().Is4() || subnet.Masked() != subnet {
				return Invalid("the subnet of the network %s is no IPv4 network such as 10.231.0.0/20", n.Name)
			}
		}
		if err := words("the labels of the network "+n.Name, n.Create.Labels); err != nil {
			return err
		}
	}
	return nil
}

func validDNS(r apigen.ServiceRequest) error {
	d := r.Dns
	switch {
	case d == nil:
		return nil
	case (len(d.Servers) == 0) == (d.Resolver == nil):
		return Invalid("dns needs either servers or a resolver")
	case len(d.Servers) > maxServers:
		return Invalid("dns.servers has more than %d entries", maxServers)
	case d.Resolver != nil && (!serviceName.MatchString(d.Resolver.Service) || !network(d.Resolver.Network)):
		return Invalid("dns.resolver needs the name of a service and that of a network")
	}
	for _, s := range d.Servers {
		if a, err := netip.ParseAddr(s); err != nil || a.Zone() != "" {
			return Invalid("one of dns.servers is no IP address")
		}
	}
	return nil
}

func validPorts(r apigen.ServiceRequest) error {
	if len(r.Ports) > maxPorts {
		return Invalid("ports has more than %d entries", maxPorts)
	}
	type port struct {
		number   int32
		protocol apigen.ServiceProtocol
	}
	seen := map[port]bool{}
	for _, p := range r.Ports {
		if err := validPort(p.Target); err != nil {
			return err
		}
		if p.Published == nil {
			continue
		}
		if err := validPort(*p.Published); err != nil {
			return err
		}
		at := port{*p.Published, protocolOf(p)}
		if seen[at] {
			return Invalid("the port %d is published twice", *p.Published)
		}
		seen[at] = true
	}
	return nil
}

func protocolOf(p apigen.ServicePort) apigen.ServiceProtocol {
	if p.Protocol.IsZero() {
		return apigen.ServiceProtocolTcp
	}
	return p.Protocol
}

func validServiceMounts(r apigen.ServiceRequest) error {
	if len(r.Volumes) > maxMounts || len(r.Binds) > maxMounts || len(r.Directories) > maxMounts {
		return Invalid("volumes, binds or directories has more than %d entries", maxMounts)
	}
	seen := map[string]bool{}
	for _, v := range r.Volumes {
		switch {
		case !dockerName.MatchString(v.Name):
			return Invalid("the name of a volume is not of the form %s", dockerName)
		case strings.HasPrefix(v.Name, ownVolumes):
			return Invalid("the volume %s has a name that begins with %s: that is a container's own", v.Name, ownVolumes)
		case !mountable(v.Path):
			return Invalid("the path of the volume %s is not absolute and in its shortest form, or it is /", v.Name)
		case seen[v.Path]:
			return Invalid("two things are mounted at the path of the volume %s", v.Name)
		}
		seen[v.Path] = true
	}
	for i, b := range r.Binds {
		switch {
		case !absolute(b.Source) || path.Clean(b.Source) != b.Source:
			return Invalid("the source of bind %d is not absolute and in its shortest form", i+1)
		case !mountable(b.Path):
			return Invalid("the path of bind %d is not absolute and in its shortest form, or it is /", i+1)
		case seen[b.Path]:
			return Invalid("two things are mounted at the path of bind %d", i+1)
		}
		seen[b.Path] = true
	}
	for i, d := range r.Directories {
		switch {
		case !dirName.MatchString(d.Name):
			return Invalid("the name of directory %d is not of the form %s", i+1, dirName)
		case !mountable(d.Path):
			return Invalid("the path of the directory %s is not absolute and in its shortest form, or it is /", d.Name)
		case seen[d.Path]:
			return Invalid("two things are mounted at the path of the directory %s", d.Name)
		}
		seen[d.Path] = true
	}
	return nil
}

// serviceDirectoryAccess enforces project ownership and /srv layout rules for Swarm services, returning the resolved project slug.
func (n *Nodes) serviceDirectoryAccess(r apigen.ServiceRequest, callerProject, callerService string) (string, error) {
	crossProject := callerService == "" || (n.Core.Owner != "" && callerService == n.Core.Owner)
	for _, b := range r.Binds {
		if b.Source == "/srv" || strings.HasPrefix(b.Source, "/srv/") {
			rest := strings.TrimPrefix(b.Source, "/srv")
			rest = strings.TrimPrefix(rest, "/")
			parts := strings.Split(rest, "/")
			if rest == "" || len(parts) < 3 {
				return "", refusal("directory-refused", "the bind source %q is not allowed: /srv mounts must be under /srv/<project>/<component>/<name>", b.Source)
			}
			if !crossProject {
				if callerProject == "" {
					return "", refusal("directory-refused", "the caller's token names no project, and a /srv bind has to be in /srv/<project>/<component>/<name>")
				}
				if parts[0] != callerProject {
					return "", refusal("directory-refused", "the bind source %q is not allowed: a service of the project %s may only mount under /srv/%s/<component>/<name>", b.Source, callerProject, callerProject)
				}
			}
		}
	}
	project := r.Project
	if !crossProject {
		if project != "" {
			if callerProject == "" || project != callerProject {
				return "", refusal("directory-refused", "project %q is not allowed: a service of the project %q may only request directories for its own project", project, callerProject)
			}
		} else if len(r.Directories) > 0 {
			if callerProject == "" {
				return "", refusal("directory-refused", "the caller's token names no project, and a directory has to be in /srv/<project>/<component>/<name>")
			}
			if !slugName.MatchString(callerProject) {
				return "", refusal("directory-refused", "the project %q of the caller's token is not a valid project slug", callerProject)
			}
			project = callerProject
		}
	} else if len(r.Directories) > 0 && project == "" {
		return "", Invalid("project is required when directories are requested")
	}
	return project, nil
}

func mountable(p string) bool { return absolute(p) && path.Clean(p) == p && p != "/" }

func validSecretFiles(r apigen.ServiceRequest) error {
	if len(r.SecretFiles) > maxMounts {
		return Invalid("secretFiles has more than %d entries", maxMounts)
	}
	paths, contents := map[string]bool{}, map[string]string{}
	for i, f := range r.SecretFiles {
		if !secretName.MatchString(f.Secret) { // not shown: somebody may have mixed up name and content
			return Invalid("the secret of secretFiles %d is not of the form %s", i+1, secretName)
		}
		before, again := contents[f.Secret]
		switch {
		case len(f.Path) > 255 || !within(f.Path):
			return Invalid("the path of the secret %s is not relative and in its shortest form", f.Secret)
		case paths[f.Path]:
			return Invalid("two secrets are at the path of the secret %s", f.Secret)
		case len(f.Content) > maxSecretContent:
			return Invalid("the content of the secret %s has more than %d bytes", f.Secret, maxSecretContent)
		case again && before != f.Content:
			return Invalid("the secret %s has two contents", f.Secret)
		case f.Mode != nil && (*f.Mode < 0 || *f.Mode > 0o777):
			return Invalid("the mode of the secret %s is not 0 to %d", f.Secret, 0o777)
		case !number(f.Uid) || !number(f.Gid):
			return Invalid("uid or gid of the secret %s is no number", f.Secret)
		}
		if err := words("the labels of the secret "+f.Secret, f.Labels); err != nil {
			return err
		}
		paths[f.Path], contents[f.Secret] = true, f.Content
	}
	return nil
}

// number reports whether id is that of a user or a group, or left out.
func number(id string) bool {
	n, err := strconv.ParseUint(id, 10, 31)
	return id == "" || err == nil && strconv.FormatUint(n, 10) == id
}

// between checks a number that may be left out.
func between(field string, n *int32, least, most int32) error {
	if n != nil && (*n < least || *n > most) {
		return Invalid("%s is %d, not %d to %d", field, *n, least, most)
	}
	return nil
}

func firstOf(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func validHealth(r apigen.ServiceRequest) error {
	h := r.Health
	if h == nil {
		return nil
	}
	if h.Command == "" || len(h.Command) > maxPath || strings.ContainsRune(h.Command, 0) {
		return Invalid("health.command is not 1 to %d bytes without a NUL character", maxPath)
	}
	return firstOf(between("health.intervalSeconds", h.IntervalSeconds, 1, maxSeconds), between("health.timeoutSeconds", h.TimeoutSeconds, 1, maxSeconds),
		between("health.retries", h.Retries, 1, 100), between("health.startPeriodSeconds", h.StartPeriodSeconds, 0, maxSeconds))
}

func validTimes(r apigen.ServiceRequest) error {
	if r.Update != nil {
		if err := between("update.monitorSeconds", r.Update.MonitorSeconds, 0, maxSeconds); err != nil {
			return err
		}
	}
	return firstOf(between("stopGraceSeconds", r.StopGraceSeconds, 0, maxSeconds), between("timeoutSeconds", r.TimeoutSeconds, 1, maxSeconds))
}

func validVolatile(r apigen.ServiceRequest) error {
	if r.Volatile == nil {
		return nil
	}
	if len(r.Volatile.Environment) > maxEntries || len(r.Volatile.ContainerLabels) > maxEntries {
		return Invalid("volatile has more than %d names", maxEntries)
	}
	for _, name := range slices.Concat(r.Volatile.Environment, r.Volatile.ContainerLabels) {
		if !variable(name) {
			return Invalid("a name in volatile is not 1 to 256 printable characters without a space, = or comma")
		}
	}
	return nil
}

func or[T any](p *T, otherwise T) T {
	if p == nil {
		return otherwise
	}
	return *p
}

func all(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func list[T any](s []T) []T { return append([]T{}, s...) }

// define is what may be stored of a request in the open, and what the agent gets of it: without its secrets, with the
// defaults, and with the swarm and the node as Docker names them.
func define(r apigen.ServiceRequest, project, swarm string, node *string) apigen.ServiceDefinition {
	d := apigen.ServiceDefinition{
		Consumer: r.Consumer, Swarm: swarm, Name: r.Name, Deployment: r.Deployment, Replicas: *r.Replicas, Image: r.Image, Node: node, MemoryMb: r.MemoryMb,
		Init: is(r.Init), Entrypoint: r.Entrypoint, Command: r.Command, WorkingDirectory: orNil(r.WorkingDirectory), User: orNil(r.User), Groups: list(r.Groups),
		Environment: all(r.Environment), Labels: all(r.Labels), ContainerLabels: all(r.ContainerLabels), Capabilities: list(r.Capabilities), Sysctls: all(r.Sysctls),
		Networks: []apigen.DefinedNetwork{}, Dns: nil, Ports: []apigen.DefinedPort{}, Volumes: []apigen.DefinedVolume{}, Binds: []apigen.DefinedBind{},
		Project: project, Component: r.Component,
		SecretFiles: []apigen.DefinedSecretFile{}, Health: nil, Update: apigen.DefinedUpdate{Order: apigen.ServiceUpdateOrderStopFirst, MonitorSeconds: defaultMonitor},
		StopGraceSeconds: or(r.StopGraceSeconds, defaultGrace), TimeoutSeconds: or(r.TimeoutSeconds, defaultTimeout),
		Volatile: apigen.DefinedVolatile{Environment: []string{}, ContainerLabels: []string{}},
	}
	for _, n := range r.Networks {
		v := apigen.DefinedNetwork{Name: n.Name, Aliases: list(n.Aliases), Create: nil}
		if c := n.Create; c != nil {
			v.Create = &apigen.DefinedNetworkCreate{Encrypted: is(c.Encrypted), Subnet: orNil(c.Subnet), Labels: all(c.Labels)}
		}
		d.Networks = append(d.Networks, v)
	}
	if r.Dns != nil {
		d.Dns = &apigen.DefinedDns{Servers: list(r.Dns.Servers), Resolver: r.Dns.Resolver}
	}
	for _, p := range r.Ports {
		v := apigen.DefinedPort{Target: p.Target, Published: p.Published, Protocol: protocolOf(p), Mode: p.Mode}
		if v.Mode.IsZero() {
			v.Mode = apigen.ServicePublishModeIngress
		}
		d.Ports = append(d.Ports, v)
	}
	for _, v := range r.Volumes {
		d.Volumes = append(d.Volumes, apigen.DefinedVolume{Name: v.Name, Path: v.Path, ReadOnly: is(v.ReadOnly)})
	}
	for _, b := range r.Binds {
		d.Binds = append(d.Binds, apigen.DefinedBind{Source: b.Source, Path: b.Path, ReadOnly: is(b.ReadOnly)})
	}
	for _, dir := range r.Directories {
		dd := apigen.DefinedDirectory{
			Name:     dir.Name,
			Source:   "/srv/" + project + "/" + r.Component + "/" + dir.Name,
			Path:     dir.Path,
			ReadOnly: is(dir.ReadOnly),
			Shared:   is(dir.Shared),
		}
		if is(dir.Cache) {
			t := true
			dd.Cache = &t
		}
		d.Directories = append(d.Directories, dd)
	}
	for _, f := range r.SecretFiles {
		v := apigen.DefinedSecretFile{Secret: f.Secret, Path: f.Path, Mode: or(f.Mode, defaultSecretMode), Uid: f.Uid, Gid: f.Gid, Labels: all(f.Labels), Existing: nil}
		if f.Content == "" {
			existing := true
			v.Existing = &existing
		}
		if v.Uid == "" {
			v.Uid = "0"
		}
		if v.Gid == "" {
			v.Gid = "0"
		}
		d.SecretFiles = append(d.SecretFiles, v)
	}
	if h := r.Health; h != nil {
		d.Health = &apigen.DefinedHealth{Command: h.Command, IntervalSeconds: or(h.IntervalSeconds, defaultInterval), TimeoutSeconds: or(h.TimeoutSeconds, defaultCheck),
			Retries: or(h.Retries, defaultRetries), StartPeriodSeconds: or(h.StartPeriodSeconds, 0)}
	}
	if u := r.Update; u != nil {
		d.Update.MonitorSeconds = or(u.MonitorSeconds, defaultMonitor)
		if !u.Order.IsZero() {
			d.Update.Order = u.Order
		}
	}
	if v := r.Volatile; v != nil {
		d.Volatile = apigen.DefinedVolatile{Environment: list(v.Environment), ContainerLabels: list(v.ContainerLabels)}
	}
	return d
}

// volumesOf are the names of the volumes of a definition, each once.
func volumesOf(d apigen.ServiceDefinition) []string {
	names := map[string]bool{}
	for _, v := range d.Volumes {
		names[v.Name] = true
	}
	return append([]string{}, slices.Sorted(maps.Keys(names))...)
}
