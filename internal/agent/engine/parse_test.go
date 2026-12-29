package engine

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

// The documents here are cut from the examples of the API's documents (v1.44, v1.52) and from what the daemon's source writes.

const inspected = `{"Id":"ba033ac4401106a3b513bc9d639eee123ad78ca3616b921167cd74b20e25ed39","Created":"2025-02-17T17:43:39.64001363Z","Path":"/bin/sh","Args":["-c","exit 9"],
"State":{"Status":"exited","Running":false,"Paused":false,"Restarting":false,"OOMKilled":true,"Dead":false,"Pid":0,"ExitCode":137,"Error":"","StartedAt":"2025-02-17T17:43:40.123456789Z","FinishedAt":"2025-02-17T17:44:00.5+01:00",
"Health":{"Status":"unhealthy","FailingStreak":2,"Log":[{"Start":"2019-12-22T10:59:05.6385933Z","End":"2019-12-22T10:59:05.8078452Z","ExitCode":0,"Output":""}]}},
"Image":"sha256:72297848456d5d37d1262630108ab308d3e9ec7ed1c3286a32fe09856619a782","ResolvConfPath":"/etc/resolv.conf","Name":"/funny_chatelet","RestartCount":2,"Driver":"overlayfs","Platform":"linux",
"HostConfig":{"Binds":null,"NetworkMode":"nodes-containers","PortBindings":{},"RestartPolicy":{"Name":"on-failure","MaximumRetryCount":4},"Memory":67108864,"MemorySwap":67108864,"Init":null,"CapAdd":null,"ShmSize":67108864,"Mounts":[{"Type":"volume","Source":"work","Target":"/w","VolumeOptions":{"Subpath":"a"}}]},
"Mounts":[{"Type":"volume","Name":"work","Source":"/var/lib/docker/volumes/work/_data","Destination":"/w","Driver":"local","Mode":"z","RW":true,"Propagation":""}],
"Config":{"Hostname":"ba033ac44011","Tty":true,"Env":["TOKEN=x"],"Cmd":["sh"],"Image":"debian:12","Volumes":null,"Entrypoint":null,"Labels":{"a":"b"}},
"NetworkSettings":{"SandboxID":"","Ports":{},"Networks":{"nodes-containers":{"IPAMConfig":null,"Links":null}}}}`

func TestParseDetails(t *testing.T) {
	d, err := parseDetails([]byte(inspected))
	if err != nil {
		t.Fatal(err)
	}
	s := d.State
	if d.Name != "funny_chatelet" || d.Image != "debian:12" || !strings.HasPrefix(d.ImageID, "sha256:7229") || !d.TTY || d.RestartCount != 2 || d.Restart != (RestartPolicy{"on-failure", 4}) ||
		d.Memory != 64<<20 || d.NetworkMode != "nodes-containers" || !slices.Equal(d.Mounts, []MountPoint{{Type: "volume", Name: "work", Source: "/var/lib/docker/volumes/work/_data", Destination: "/w", RW: true}}) || d.Labels["a"] != "b" {
		t.Errorf("%+v %+v", d.Name, d.Mounts)
	}
	if s.Status != StateExited || !s.OOMKilled || s.ExitCode != 137 || s.Health != "unhealthy" || s.StartedAt.Nanosecond() != 123456789 || s.FinishedAt.UTC().Hour() != 16 {
		t.Errorf("%+v", s)
	}
	d, err = parseDetails([]byte(`{"Id":"x","State":{"Status":"created","StartedAt":"0001-01-01T00:00:00Z","FinishedAt":""},"Config":{"Labels":null},"HostConfig":{"RestartPolicy":{"Name":"","MaximumRetryCount":0}}}`))
	if err != nil || !d.State.StartedAt.IsZero() || !d.State.FinishedAt.IsZero() || d.State.Health != "" {
		t.Errorf("%+v, %v", d.State, err)
	}
}

func TestParseStats(t *testing.T) {
	for what, test := range map[string]struct {
		raw  string
		want int64
		held int64
		is   bool
		late int64 // not written yet
	}{
		"v2":          {`{"read":"2025-01-16T13:55:22.165243637Z","memory_stats":{"usage":6000,"limit":8000,"stats":{"anon":4000,"inactive_file":1500,"active_file":10,"slab_reclaimable":90,"file_dirty":700,"file_writeback":30}}}`, 4500, 4400, true, 730},
		"v1":          {`{"read":"2025-01-16T13:55:22.165243637Z","memory_stats":{"usage":6000,"max_usage":7000,"limit":8000,"stats":{"inactive_file":1,"total_inactive_file":2000,"active_file":2,"total_active_file":500,"dirty":1,"total_dirty":40,"total_writeback":2}}}`, 4000, 3500, true, 42},
		"tmpfs":       {`{"read":"2025-01-16T13:55:22.165243637Z","memory_stats":{"usage":6000,"limit":8000,"stats":{"anon":1000,"file":4900,"shmem":4500,"inactive_anon":5500,"inactive_file":400,"active_file":0}}}`, 5600, 5600, true, 0},
		"odd cache":   {`{"read":"2025-01-16T13:55:22.165243637Z","memory_stats":{"usage":60,"limit":8000,"stats":{"inactive_file":61,"file_dirty":70}}}`, 60, 0, true, 61},
		"not running": {`{"id":"x","name":"/x","os_type":"linux","read":"0001-01-01T00:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":0}},"memory_stats":{},"pids_stats":{}}`, 0, 0, false, 0},
	} {
		var b statsBody
		if err := json.Unmarshal([]byte(test.raw), &b); err != nil {
			t.Fatal(err)
		}
		if s := b.stats(); s.MemoryUsed != test.want || s.MemoryHeld != test.held || s.MemoryUnwritten != test.late || s.Measured != test.is || s.At.IsZero() == test.is {
			t.Errorf("%s: %+v", what, s)
		}
	}
}

func TestParseVolumeSizes(t *testing.T) {
	const item = `{"CreatedAt":"2025-06-07T20:31:11Z","Driver":"local","Labels":{"a":"b"},"Mountpoint":"/m","Name":"work","Options":null,"Scope":"local","UsageData":{"RefCount":2,"Size":10920}}`
	for what, raw := range map[string]string{
		"until 1.51": `{"LayersSize":0,"Images":null,"Containers":null,"Volumes":[` + item + `],"BuildCache":null}`,
		"1.52":       `{"VolumeUsage":{"ActiveCount":1,"TotalCount":1,"TotalSize":10920,"Items":[` + item + `]}}`,
	} {
		var b sizesBody
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			t.Fatal(err)
		}
		if s := b.sizes(); len(s) != 1 || s[0].Name != "work" || s[0].Bytes != 10920 || s[0].Containers != 2 || s[0].Labels["a"] != "b" {
			t.Errorf("%s: %+v", what, s)
		}
	}
}

func TestParseReference(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for image, want := range map[string]Reference{
		"app":                                {"app", "latest", ""},
		"app:1.2":                            {"app", "1.2", ""},
		"team/app":                           {"team/app", "latest", ""},
		"localhost:5000/app":                 {"localhost:5000/app", "latest", ""},
		"registry.example:5000/a/b__c:v1":    {"registry.example:5000/a/b__c", "v1", ""},
		"registry.example:5000/a@" + digest:  {"registry.example:5000/a", "", digest},
		"registry.example/a:1@" + digest:     {"registry.example/a", "1", digest},
		"[2001:db8::1]:5000/a":               {"[2001:db8::1]:5000/a", "latest", ""},
		"qits-artifacts.example.org/x/y-z_1": {"qits-artifacts.example.org/x/y-z_1", "latest", ""},
	} {
		if got, err := ParseReference(image); err != nil || got != want {
			t.Errorf("%s: %+v, %v", image, got, err)
		}
	}
	for _, image := range []string{"", ":1", "app:", "app@", "app@sha256:12", "a b", "/app", "app/", "../x", "a//b", "app?x=1", "app:1:2", "app\n"} {
		if got, err := ParseReference(image); err == nil {
			t.Errorf("%q is taken as %+v", image, got)
		}
	}
	if got := (Reference{"a", "1", digest}).String(); got != "a@"+digest {
		t.Error(got)
	}
	i := Image{RepoDigests: []string{"other@sha256:1", "alpine@sha256:2"}}
	if i.Digest("docker.io/library/alpine:3") != "sha256:2" || i.Digest("new") != "sha256:1" || (Image{}).Digest("a") != "" {
		t.Error("the wrong digest")
	}
}

func TestLoginHeader(t *testing.T) {
	raw, err := base64.URLEncoding.DecodeString((Login{"a", "?>ÿ~"}).header())
	if err != nil || string(raw) != `{"username":"a","password":"?\u003eÿ~"}` {
		t.Errorf("%s, %v", raw, err)
	}
}

func TestPullStream(t *testing.T) {
	follow := func(stream string) (all []Progress, err error) {
		err = new(Client).follow(t.Context(), strings.NewReader(stream), func() {}, hidden{}, func(p Progress) { all = append(all, p) })
		return all, err
	}
	// As the overlay2 store writes it.
	all, err := follow(`{"status":"Pulling from library/alpine","id":"3.20"}` + "\r\n" +
		`{"status":"Pulling fs layer","progressDetail":{},"id":"94e9d8af2201"}` + "\r\n" +
		`{"status":"Already exists","progressDetail":{},"id":"0a9a5dfd008f"}` + "\r\n" +
		`{"status":"Downloading","progressDetail":{"current":37254,"total":3630000},"progress":"[>    ]  37.25kB/3.63MB","id":"94e9d8af2201"}` + "\r\n" +
		`{"status":"Verifying Checksum","progressDetail":{},"id":"94e9d8af2201"}` + "\r\n" +
		`{"status":"Download complete","progressDetail":{},"id":"94e9d8af2201"}` + "\r\n" +
		`{"status":"Extracting","progressDetail":{"current":65536,"total":3630000},"progress":"[>  ]","id":"94e9d8af2201"}` + "\r\n" +
		`{"status":"Pull complete","progressDetail":{},"id":"94e9d8af2201"}` + "\r\n" +
		`{"status":"Digest: sha256:de4fe7064d8f98419ea6b49190df1abbf43450c1702eeb864fe9ced453c1cc5f"}` + "\r\n" +
		`{"status":"Status: Downloaded newer image for alpine:3.20"}` + "\r\n")
	want := []Progress{{1, 0, 0, 0}, {2, 1, 0, 0}, {2, 1, 3630000, 37254}, {2, 1, 3630000, 3630000}, {2, 2, 3630000, 3630000}}
	if err != nil || !slices.Equal(all, want) {
		t.Errorf("%v, %v", all, err)
	}
	// As the containerd store writes it: seconds as progress, and the last lines may be missing.
	all, err = follow(`{"status":"Downloading","progressDetail":{"current":5,"total":10},"id":"a"}{"status":"Download complete","progressDetail":{"hidecounts":true},"id":"a"}
{"status":"Extracting","progressDetail":{"current":12,"units":"s"},"id":"a"}`)
	if err != nil || all[len(all)-1] != (Progress{1, 1, 10, 10}) {
		t.Errorf("%v, %v", all, err)
	}
	for stream, say := range map[string]string{
		`{"status":"Pulling from x","id":"1"}` + "\r\n" + `{"errorDetail":{"code":401,"message":"unauthorized: no"},"error":"unauthorized: no"}`: "unauthorized: no",
		`{"error":"write /var/lib/docker/tmp/x: no space left on device"}`:                                                                       "no space left",
		`{"status":"Downloading","id"`: "unexpected EOF",
		`<html>`:                       "cannot be understood",
		`{"status":"` + strings.Repeat("x", maxStreamed+10) + `"}`: "too large",
	} {
		if _, err := follow(stream); err == nil || !strings.Contains(err.Error(), say) {
			t.Errorf("%.40s: %v", stream, err)
		}
	}
}

func frame(kind byte, data string) string {
	head := []byte{kind, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(head[4:], uint32(len(data)))
	return string(head) + data
}

func TestFrames(t *testing.T) {
	const at = "2025-01-02T03:04:05.000000001Z "
	read := func(r io.Reader, o LogOptions) (Logs, error) {
		l := newLogReader(r, o)
		err := l.frames()
		return l.end(), err
	}
	stream := frame(1, at+"one ") + frame(2, at+"error\n") + frame(1, at+"line\n") + frame(1, "") + frame(1, at+"\n") + frame(3, "Error grabbing logs: unexpected EOF\n") + frame(2, at+"\xff\xfe bad")
	for name, r := range map[string]io.Reader{"at once": strings.NewReader(stream), "bytewise": iotest.OneByteReader(strings.NewReader(stream))} {
		l, err := read(r, LogOptions{Timestamps: true})
		var got []string
		for _, line := range l.Lines {
			got = append(got, line.Stream+":"+line.Text)
			if line.At.Nanosecond() != 1 {
				t.Errorf("%s", line.At)
			}
		}
		if want := []string{"stdout:one line", "stderr:error", "stdout:", "stderr:\uFFFD bad"}; err != nil || !slices.Equal(got, want) || l.Problem != "Error grabbing logs: unexpected EOF" {
			t.Errorf("%s: %q, %q, %v", name, got, l.Problem, err)
		}
	}
	// Without times a line goes on over frames, and one frame may have several.
	l, err := read(strings.NewReader(frame(1, "a")+frame(1, "b\nc\nd")+frame(1, "e\n")), LogOptions{})
	if err != nil || len(l.Lines) != 3 || l.Lines[0].Text != "ab" || l.Lines[2].Text != "de" {
		t.Errorf("%+v, %v", l, err)
	}
	for name, broken := range map[string]string{"head": stream[:3], "body": stream[:20], "system": frame(3, "abc")[:9]} {
		if _, err := read(strings.NewReader(broken), LogOptions{Timestamps: true}); err != io.ErrUnexpectedEOF {
			t.Errorf("broken in the %s: %v", name, err)
		}
	}
	if _, err := read(strings.NewReader("plain text, no frames"), LogOptions{}); err != errNoFrames {
		t.Error(err)
	}
	// A character is not cut in two.
	l, _ = read(strings.NewReader(frame(1, strings.Repeat("x", MaxLine-1)+"äöü\n")), LogOptions{})
	if len(l.Lines[0].Text) != MaxLine-1 || !l.Lines[0].Cut {
		t.Errorf("%d", len(l.Lines[0].Text))
	}
}

// endless gives the same bytes again and again, n in all.
type endless struct {
	part []byte
	n    int
}

func (e *endless) Read(p []byte) (int, error) {
	if e.n <= 0 {
		return 0, io.EOF
	}
	n := copy(p, e.part[:min(len(e.part), e.n)])
	e.n -= n
	return n, nil
}

func TestLogsAreBounded(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	l := newLogReader(io.MultiReader(strings.NewReader("\x01\x00\x00\x00\xff\xff\xff\xff"), &endless{bytes.Repeat([]byte("x"), 1<<20), 300 << 20}), LogOptions{})
	if err := l.frames(); err != io.ErrUnexpectedEOF {
		t.Error(err)
	}
	if out := l.end(); len(out.Lines) != 1 || len(out.Lines[0].Text) != MaxLine || !out.Lines[0].Cut {
		t.Errorf("%d lines", len(out.Lines))
	}
	l = newLogReader(&endless{append(bytes.Repeat([]byte("x"), 10_000), '\n'), 300 << 20}, LogOptions{Limit: 1 << 30})
	if err := l.lines(stdout, -1); err != errEnough {
		t.Error(err)
	}
	size := 0
	for _, line := range l.end().Lines {
		size += len(line.Text)
	}
	if size > defaultLogBytes+MaxLine {
		t.Errorf("%d bytes", size)
	}
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 32<<20 {
		t.Errorf("%d MiB were taken", used>>20)
	}
}

// daemon is a socket at which a handler answers all but the question for the version.
func daemon(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "dkr")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = io.WriteString(w, `{"Platform":{"Name":"Docker Engine - Community"},"Version":"29.1.0","ApiVersion":"1.52","MinAPIVersion":"1.44","Os":"linux","Arch":"amd64"}`)
			return
		}
		handler(w, r)
	})}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close(); _ = os.RemoveAll(dir) })
	return New(socket)
}

func TestOddAnswers(t *testing.T) {
	for what, test := range map[string]struct {
		answer http.HandlerFunc
		say    string
	}{
		"not JSON":      {func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "geheim") }, "cannot be understood"},
		"other shape":   {func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"geheim":1}`) }, "cannot be understood"},
		"redirect":      {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", 301) }, "301"},
		"plain refusal": {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "page not found", 404) }, "404 to list containers: page not found"},
		"empty refusal": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, "Service Unavailable"},
		"long refusal":  {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, strings.Repeat("x", 1<<20), 500) }, "500"},
		"broken off": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "[")
		}, "unexpected EOF"},
		"no answer": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "EOF"},
	} {
		_, err := daemon(t, test.answer).Containers(t.Context())
		if err == nil || !strings.Contains(err.Error(), test.say) || strings.Contains(err.Error(), "geheim") || len(err.Error()) > 3000 {
			t.Errorf("%s: %.200v", what, err)
		}
		if gone := what == "broken off" || what == "no answer"; IsUnreachable(err) != gone {
			t.Errorf("%s: unreachable is %v", what, !gone)
		}
	}
	c := daemon(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "null") })
	if _, err := c.Info(t.Context()); err == nil {
		t.Error("an empty info is taken")
	}
	if list, err := c.Containers(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("%v, %v", list, err)
	}
	for _, out := range []any{new(json.RawMessage), new([]string)} {
		if err := c.read(t.Context(), "x", strings.NewReader(`["abc"]`), 7, out); err != nil {
			t.Errorf("exactly as long as it may be: %v", err)
		}
		if err := c.read(t.Context(), "x", strings.NewReader(`["abc"]`), 6, out); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("too long: %v", err)
		}
	}
}

func TestEventsOfARealDaemon(t *testing.T) {
	c := daemon(t, func(w http.ResponseWriter, r *http.Request) {
		if f := r.URL.Query().Get("filters"); f != `{"event":{"die":true},"type":{"container":true}}` || r.URL.Path != "/v1.52/events" || r.URL.Query().Get("since") != "1700000000.000000005" {
			t.Errorf("%s with %s", r.URL, f)
		}
		_, _ = io.WriteString(w, `{"status":"die","id":"ede54ee1afda","from":"alpine","Type":"container","Action":"die","Actor":{"ID":"ede54ee1afda","Attributes":{"com.example.some-label":"some-label-value","exitCode":"0","execDuration":"3","image":"alpine","name":"my-container"}},"scope":"local","time":1629574695,"timeNano":1629574695515050031}
{"Type":"container","Action":"exec_create: sh -c echo geheim","Actor":{"ID":"x","Attributes":{}},"scope":"local","time":1629574695}
`)
	})
	s, err := c.Events(t.Context(), EventFilter{Types: []string{"container"}, Actions: []string{"die"}, Since: time.Unix(1700000000, 5)})
	if err != nil {
		t.Fatal(err)
	}
	if e, err := s.Next(); err != nil || e.Type != "container" || e.Action != "die" || e.ID != "ede54ee1afda" || e.Attributes["exitCode"] != "0" || e.At.UnixNano() != 1629574695515050031 {
		t.Errorf("%+v, %v", e, err)
	}
	if e, err := s.Next(); err != nil || e.Action != "exec_create" || e.Detail != "" || e.At.Unix() != 1629574695 {
		t.Errorf("%+v, %v", e, err)
	}
	if _, err := s.Next(); !IsUnreachable(err) {
		t.Errorf("at the end: %v", err)
	}
}

func TestSocketThatMayNotBeOpened(t *testing.T) {
	for _, cause := range []error{syscall.EACCES, syscall.ECONNREFUSED, syscall.ENOENT} {
		err := new(Client).failure(t.Context(), "x", &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", cause)})
		if !IsUnreachable(err) {
			t.Errorf("%v", err)
		}
	}
}
