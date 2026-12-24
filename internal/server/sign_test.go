package server_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	peersPath  = "/nodes/api/agent/peers"
	reportPath = "/nodes/api/agent/report"
)

// A token is for one call: its method, its path and its body. In the private network the agents of before do not say so.
func TestATokenIsForOneCall(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	e.Join(t, "laptop", "laptop")
	raw, _ := json.Marshal(testkit.ReportBody(27812, []string{"192.168.1.20"}))
	body := string(raw)
	other := strings.Replace(body, "192.168.1.20", "192.168.66.6", 1)
	report := func(method, path, signed, sent string) func() (int, http.Header, []byte) {
		return func() (int, http.Header, []byte) {
			return e.Call(t, "", "PUT", reportPath, sent, e.Bound(t, testkit.ID(1), "laptop", method, path, signed)...)
		}
	}
	private := e.URL
	for where, url := range map[string]string{"private": private, "public": e.Public(t, server.NewLimits())} {
		e.URL = url
		for what, call := range map[string]func() (int, http.Header, []byte){
			"a token for the list": report("GET", peersPath, "", body),
			"another method":       report("GET", reportPath, body, body),
			"another path":         report("PUT", peersPath, body, body),
			"another body":         report("PUT", reportPath, body, other),
			"more behind the body": report("PUT", reportPath, body, body+" "),
			"no body":              report("PUT", reportPath, body, ""),
			"a report's token for the list": func() (int, http.Header, []byte) {
				return e.Call(t, "", "GET", peersPath, nil, e.Bound(t, testkit.ID(1), "laptop", "PUT", reportPath, body)...)
			},
		} {
			if status, _, got := call(); status != 401 || !strings.Contains(string(got), "agent-refused") {
				t.Errorf("%s, %s: %d %s", where, what, status, got)
			}
		}
		if status, _, got := report("PUT", reportPath, body, body)(); status != 204 {
			t.Errorf("%s: %d %s", where, status, got)
		}
		want := map[string]int{"private": 200, "public": 401}[where]
		if status, _, got := e.Call(t, "", "GET", peersPath, nil, e.Agent(t, testkit.ID(1), "laptop")...); status != want {
			t.Errorf("%s, an agent of before: %d %s", where, status, got)
		}
	}
	e.URL = private
	var n int
	if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM reported_address WHERE host(address) = '192.168.66.6'").Scan(&n); err != nil || n != 0 {
		t.Errorf("%d addresses of a report that the agent never sent, %v", n, err)
	}
}

// Every answer to an agent is signed for its request, whatever it is.
func TestEveryAnswerIsSigned(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	token := e.Token(t, "laptop")
	secret, key, _ := strings.Cut(token, ".")
	if key != base64.RawURLEncoding.EncodeToString(testkit.ServiceKey()) {
		t.Errorf("the join token names the key %q", key)
	}
	private := e.URL
	outside := e.Public(t, server.NewLimits())
	check := func(what string, status int, header http.Header, body []byte, want jwt.MapClaims) {
		t.Helper()
		got := jwt.MapClaims{}
		if _, err := jwt.ParseWithClaims(header.Get("Answer-Signature"), got, func(*jwt.Token) (any, error) { return testkit.ServiceKey(), nil },
			jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithoutClaimsValidation()); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		want["iss"], want["iat"], want["status"], want["body"], want["tag"] =
			"nodes-control."+testkit.Domain, float64(e.Clock.Now().Unix()), float64(status), testkit.Sum(body), header.Get("ETag")
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s:\n%v, want\n%v", what, got, want)
		}
		if named := header.Get("Nodes-Service-Key"); (named != "") != (e.URL == private) || named != "" && named != key {
			t.Errorf("%s: the key named at %s is %q", what, e.URL, named)
		}
	}
	for _, url := range []string{private, outside} {
		e.URL = url
		for what, token := range map[string]string{"a join": token, "a join of before": token, "a refused join": "x"} {
			sent, _ := json.Marshal(testkit.JoinBody(token, "laptop"))
			if what != "a refused join" {
				e.URL = private
				token = e.Token(t, "laptop")
				body := testkit.JoinBody(token, "laptop")
				if what == "a join of before" {
					body["token"] = token // all of it
				}
				sent, _ = json.Marshal(body)
			}
			status, header, body := e.Call(t, "", "POST", "/join", string(sent))
			if (status == 200) != (what != "a refused join") {
				t.Errorf("%s: %d %s", what, status, body)
			}
			check(what, status, header, body, jwt.MapClaims{"req": testkit.Sum(sent), "method": "POST", "path": "/join", "sent": testkit.Sum(sent)})
		}
		var tag string
		call := func(what string, want int, change func(jwt.MapClaims), more ...string) {
			claims := e.Claims(testkit.ID(1))
			claims["htm"], claims["htu"], claims["body"] = "GET", peersPath, testkit.Sum(nil)
			if change != nil {
				change(claims)
			}
			token := testkit.Sign(t, "laptop", claims)
			status, header, body := e.Call(t, "", "GET", peersPath, nil, append([]string{"Nodes-Agent-Token", token}, more...)...)
			if status != want {
				t.Errorf("%s: %d %s", what, status, body)
			}
			tag = header.Get("ETag")
			check(what, status, header, body, jwt.MapClaims{"req": testkit.Sum([]byte(token)), "method": "GET", "path": peersPath, "sent": ""})
		}
		call("a list", 200, nil)
		call("nothing new", 304, nil, "If-None-Match", tag)
		call("a wrong clock", 401, func(c jwt.MapClaims) { c["iat"], c["exp"] = 1, 60 })
		call("another audience", 401, func(c jwt.MapClaims) { c["aud"] = "x" })
	}
	e.URL = private
	if log := e.Log.String(); strings.Contains(log, secret) {
		t.Error("a join token in the log")
	}
}

// The first use makes the key, once; a new one is there at once, and nobody is told the private half.
func TestTheServiceKey(t *testing.T) {
	e := testkit.Start(t)
	e.Exec(t, "DELETE FROM service_key")
	var wg sync.WaitGroup
	keys := make([]string, 8)
	for i := range keys {
		wg.Go(func() {
			key, err := e.Nodes.ServiceKey(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			keys[i] = string(key)
		})
	}
	wg.Wait()
	for _, k := range keys {
		if k == "" || k != keys[0] {
			t.Error("two keys")
		}
	}
	e.Exec(t, "DELETE FROM service_key")
	if key, err := e.Nodes.ServiceKey(t.Context()); err != nil || string(key) == keys[0] {
		t.Errorf("no new key: %v", err)
	}
	if log := e.Log.String(); strings.Contains(log, base64.RawURLEncoding.EncodeToString([]byte(keys[0][:32]))) || !strings.Contains(log, "a new key signs") {
		t.Error(log)
	}
}
