package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	arbor "github.com/arbordb-io/go-sdk"

	"github.com/arbordb-io/cli/internal/auth"
)

const testSecret = "arb_test_secret_value"

// world is the sign-in service, the console and the database, as far as the tool sees them.
type world struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	now        time.Time
	pending    []string // answers to polls before the sign-in is approved
	serial     int      // the current token pair; older ones are refused
	refreshes  int
	instances  []map[string]any
	namespaces []map[string]any
	keys       map[string][]string // live key ID to namespace IDs
	refuse     map[string][2]string
	calls      []string
	teams      []string // X-Tenant-Id per call
	opened     []string
	onSleep    func()
	dials      []arbor.Config
	pingErrs   int
	mock       arbor.MockClient
	store      *memStore
	env        map[string]string
	dir        string
	config     string
}

type memStore struct {
	mu sync.Mutex
	s  *auth.Session
}

func (m *memStore) Load() (auth.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.s == nil {
		return auth.Session{}, auth.ErrSignedOut
	}
	return *m.s, nil
}
func (m *memStore) Save(s auth.Session) error { m.mu.Lock(); defer m.mu.Unlock(); m.s = &s; return nil }
func (m *memStore) Delete() error             { m.mu.Lock(); defer m.mu.Unlock(); m.s = nil; return nil }

func newWorld(t *testing.T) *world {
	w := &world{
		t: t, now: time.Now(), keys: map[string][]string{}, refuse: map[string][2]string{}, store: &memStore{},
		env: map[string]string{}, dir: t.TempDir(), config: t.TempDir(),
		instances:  []map[string]any{instanceRow("i-1", "app", "NONPROD", "provisioned"), instanceRow("i-2", "live", "PROD", "provisioned")},
		namespaces: []map[string]any{{"id": "n-1", "name": "support", "dims": 1536, "requireIsolation": false}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /user_management/authorize/device", w.device)
	mux.HandleFunc("POST /user_management/authenticate", w.authenticate)
	mux.HandleFunc("POST /graphql", w.graphql)
	w.srv = httptest.NewServer(mux)
	t.Cleanup(w.srv.Close)
	w.env["ARBORDB_AUTH_URL"], w.env["ARBORDB_API_URL"], w.env["ARBORDB_CLIENT_ID"] = w.srv.URL, w.srv.URL, "client_cli"
	return w
}

func instanceRow(id, name, env, status string) map[string]any {
	return map[string]any{"id": id, "name": name, "slug": name + "-slug", "environment": env, "status": status, "instanceClass": "dev", "hostname": name + ".example.test"}
}

func (w *world) device(rw http.ResponseWriter, r *http.Request) {
	if r.FormValue("client_id") != "client_cli" {
		w.t.Errorf("client_id = %q", r.FormValue("client_id"))
	}
	fmt.Fprintf(rw, `{"device_code":"device-secret","user_code":"ABCD-EFGH","verification_uri":"https://auth.test/device","verification_uri_complete":"https://auth.test/device?user_code=ABCD-EFGH","expires_in":300,"interval":5}`)
}

func (w *world) authenticate(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	refuse := func(code string) {
		rw.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(rw, `{"error":%q}`, code)
	}
	switch r.FormValue("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		if r.FormValue("device_code") != "device-secret" {
			w.t.Error("wrong device code")
		}
		if len(w.pending) > 0 {
			code := w.pending[0]
			w.pending = w.pending[1:]
			if code == "500" {
				rw.WriteHeader(500)
				return
			}
			refuse(code)
			return
		}
	case "refresh_token":
		if r.FormValue("refresh_token") != fmt.Sprintf("refresh-%d", w.serial) {
			refuse("invalid_grant")
			return
		}
		w.refreshes++
	}
	w.serial++
	fmt.Fprintf(rw, `{"access_token":%q,"refresh_token":"refresh-%d"}`, w.token(), w.serial)
}

func (w *world) token() string {
	claims := fmt.Sprintf(`{"exp":%d,"n":%d}`, w.now.Add(5*time.Minute).Unix(), w.serial)
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
}

func (w *world) graphql(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var req struct {
		Query     string
		Variables map[string]any
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	op := strings.FieldsFunc(req.Query, func(r rune) bool { return r == ' ' || r == '(' })[1]
	w.calls = append(w.calls, op)
	w.teams = append(w.teams, r.Header.Get("X-Tenant-Id"))
	refuse := func(code, message string) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"data": nil, "errors": []any{map[string]any{"message": message, "extensions": map[string]any{"code": code}}}})
	}
	if r.Header.Get("Authorization") != "Bearer "+w.token() {
		refuse("UNAUTHENTICATED", "unauthenticated")
		return
	}
	if e, ok := w.refuse[op]; ok {
		refuse(e[0], e[1])
		return
	}
	v := req.Variables
	page := func(rows any) map[string]any {
		edges := []any{}
		for _, row := range rows.([]map[string]any) {
			edges = append(edges, map[string]any{"node": row})
		}
		return map[string]any{"edges": edges, "pageInfo": map[string]any{"hasMore": false, "nextCursor": ""}}
	}
	var data any
	switch op {
	case "Me":
		own := map[string]any{"id": "t-1", "name": "Dana", "slug": "dana", "kind": "personal", "role": "owner"}
		team := map[string]any{"id": "t-2", "name": "Acme", "slug": "acme", "kind": "team", "role": "admin"}
		active := own
		if r.Header.Get("X-Tenant-Id") == "t-2" {
			active = team
		}
		data = map[string]any{"me": map[string]any{"id": "u-1", "name": "Dana", "email": "dana@example.test", "tenant": active, "availableTenants": []any{own, team}}}
	case "Instances":
		data = map[string]any{"instances": w.instances}
	case "Namespaces":
		data = map[string]any{"instance": map[string]any{"namespaces": page(w.namespaces)}}
	case "Keys":
		rows := []map[string]any{}
		for id, ns := range w.keys {
			rows = append(rows, map[string]any{"id": id, "status": "ACTIVE", "createdAt": w.now, "expiresAt": nil, "namespaceIds": ns, "namespaces": w.namespaces[:1]})
		}
		data = map[string]any{"instance": map[string]any{"apiKeys": page(rows)}}
	case "CreateNamespace":
		in := v["input"].(map[string]any)
		row := map[string]any{"id": fmt.Sprintf("n-%d", len(w.namespaces)+1), "name": in["name"], "dims": in["dims"], "requireIsolation": in["requireIsolation"]}
		w.namespaces = append(w.namespaces, row)
		data = map[string]any{"createNamespace": row}
	case "CreateKey":
		var ns []string
		for _, id := range v["namespaceIds"].([]any) {
			ns = append(ns, id.(string))
		}
		id := fmt.Sprintf("k-%d", len(w.calls))
		w.keys[id] = ns
		data = map[string]any{"createApiKey": map[string]any{"id": id, "secret": testSecret, "expiresAt": v["expiresAt"]}}
	case "RevokeKey":
		delete(w.keys, v["keyId"].(string))
		data = map[string]any{"revokeApiKey": true}
	default:
		w.t.Errorf("unexpected operation %q", op)
	}
	_ = json.NewEncoder(rw).Encode(map[string]any{"data": data})
}

// result is one finished command.
type result struct {
	code        int
	out, errOut string
}

func (w *world) run(args ...string) result { return w.answer("", false, args...) }

// answer runs a command with standard input; interactive says a person is there.
func (w *world) answer(input string, interactive bool, args ...string) result {
	w.t.Helper()
	var out, errOut bytes.Buffer
	a := &app{
		in: strings.NewReader(input), out: &out, errOut: &errOut, interactive: interactive,
		getenv: func(k string) string { return w.env[k] }, dir: w.dir, configDir: w.config,
		store: w.store, http: w.srv.Client(), now: func() time.Time { return w.now },
		openBrowser: func(u string) error { w.opened = append(w.opened, u); return nil },
		sleep: func(ctx context.Context, _ time.Duration) error {
			if w.onSleep != nil {
				w.onSleep()
			}
			return ctx.Err()
		},
		dial: func(_ context.Context, cfg arbor.Config) (arbor.Client, error) {
			w.dials = append(w.dials, cfg)
			if w.pingErrs > 0 {
				w.pingErrs--
				return nil, fmt.Errorf("refused")
			}
			return &w.mock, nil
		},
	}
	r := result{code: a.run(w.t.Context(), args)}
	r.out, r.errOut = out.String(), errOut.String()
	for _, secret := range []string{testSecret, "device-secret", "refresh-", "Bearer"} {
		if strings.Contains(r.out+r.errOut, secret) {
			w.t.Errorf("arbordb %v printed a secret (%s)", args, secret)
		}
	}
	return r
}

func (w *world) signIn() *world {
	w.t.Helper()
	if r := w.run("login"); r.code != 0 {
		w.t.Fatalf("login: %+v", r)
	}
	w.calls, w.opened, w.teams = nil, nil, nil
	return w
}
