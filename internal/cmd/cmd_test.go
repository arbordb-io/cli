package cmd

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	arbor "github.com/arbordb-io/go-sdk"

	"github.com/arbordb-io/cli/internal/auth"
	"github.com/arbordb-io/cli/internal/envfile"
)

func (w *world) file() string { return filepath.Join(w.dir, ".env.local") }

func (w *world) settings() map[string]string {
	w.t.Helper()
	got, err := envfile.Read(w.file())
	if err != nil {
		w.t.Fatal(err)
	}
	return got
}

func want(t *testing.T, r result, code int, parts ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit %d, want %d\nout: %s\nerr: %s", r.code, code, r.out, r.errOut)
	}
	for _, p := range parts {
		if !strings.Contains(r.out+r.errOut, p) {
			t.Errorf("missing %q in\nout: %s\nerr: %s", p, r.out, r.errOut)
		}
	}
}

func TestLogin(t *testing.T) {
	w := newWorld(t)
	want(t, w.run("whoami"), exitSignIn, "arbordb login")

	w.pending = []string{"authorization_pending", "slow_down", "500", "authorization_pending"}
	want(t, w.run("login"), 0, "ABCD-EFGH", "https://auth.test/device", "Signed in as dana@example.test", "acme")
	if !slices.Equal(w.opened, []string{"https://auth.test/device?user_code=ABCD-EFGH"}) {
		t.Errorf("opened %v", w.opened)
	}
	want(t, w.run("logout"), 0)
	want(t, w.run("whoami", "--json"), exitSignIn, `"code":"sign_in_required"`)

	w.pending = []string{"access_denied"}
	want(t, w.run("login", "--no-browser"), exitSignIn, "declined")
	w.pending = slices.Repeat([]string{"authorization_pending"}, 100)
	want(t, w.run("login", "--no-browser"), exitSignIn, "expired")
	if len(w.opened) != 1 {
		t.Error("--no-browser opened the browser")
	}
}

func TestSignInIsRenewed(t *testing.T) {
	w := newWorld(t).signIn()
	w.now = w.now.Add(time.Hour)
	want(t, w.run("whoami"), 0)
	if w.refreshes != 1 {
		t.Errorf("%d renewals for an expired token, want 1", w.refreshes)
	}

	// The console refuses a token that looks fine: renew once and go on.
	good := w.store.s.RefreshToken
	w.store.s.AccessToken = auth.Secret(strings.Replace(string(w.store.s.AccessToken), "h.", "x.", 1))
	want(t, w.run("whoami"), 0)
	if w.refreshes != 2 || w.store.s.RefreshToken == good {
		t.Error("a refused token was not renewed and saved")
	}

	w.now = w.now.Add(time.Hour)
	w.store.s.RefreshToken = "stale"
	want(t, w.run("whoami"), exitSignIn, "no longer valid")
}

func TestCommandsAtOnceRenewOnce(t *testing.T) {
	w := newWorld(t).signIn()
	w.now = w.now.Add(time.Hour)
	src := func() *auth.Source {
		return &auth.Source{
			WorkOS: &auth.WorkOS{BaseURL: w.srv.URL, ClientID: "client_cli", HTTP: w.srv.Client()},
			Store:  w.store, LockPath: filepath.Join(w.config, "session.lock"), Now: func() time.Time { return w.now },
		}
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := src().Token(context.Background(), ""); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if w.refreshes != 1 {
		t.Errorf("%d renewals, want 1", w.refreshes)
	}
}

func TestInitConnectsAProject(t *testing.T) {
	w := newWorld(t).signIn()
	if err := os.WriteFile(w.file(), []byte("# mine\nOTHER='a b'\nARBOR_ADDR=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.pingErrs = 3 // a new key takes a moment to reach the instance

	r := w.run("init", "--namespace", "notes", "--dims", "768", "--json")
	want(t, r, 0)
	var out struct {
		Instance, Namespace, Address, File string
		Created, Connected                 bool
		ExpiresAt                          time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(r.out), &out); err != nil {
		t.Fatalf("%v in %s", err, r.out)
	}
	if out.Instance != "app" || out.Namespace != "notes" || out.Address != "app.example.test:7474" || !out.Created || !out.Connected {
		t.Errorf("got %+v", out)
	}
	if d := out.ExpiresAt.Sub(w.now); d < 29*day || d > 31*day {
		t.Errorf("expires in %s", d)
	}

	raw, _ := os.ReadFile(w.file())
	if got := string(raw); got != "# mine\nOTHER='a b'\nARBOR_ADDR=app.example.test:7474\nARBOR_API_KEY="+testSecret+"\nARBOR_NAMESPACE=notes\n" {
		t.Errorf("file:\n%s", got)
	}
	if info, _ := os.Stat(w.file()); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	last := w.dials[len(w.dials)-1]
	if last.Plaintext || last.InsecureSkipVerify || last.Token != testSecret || last.Namespace != "notes" {
		t.Errorf("connected with %v", last)
	}
	for _, ns := range w.keys {
		if !slices.Equal(ns, []string{"n-2"}) {
			t.Errorf("key reaches %v", ns)
		}
	}

	// A second run only checks the connection.
	w.calls = nil
	want(t, w.run("init"), 0, "Connected to app.example.test:7474")
	if len(w.calls) != 0 || len(w.keys) != 1 {
		t.Errorf("second run called %v", w.calls)
	}
	want(t, w.run("init", "--namespace", "support"), exitChoose, "--replace")
	want(t, w.run("init", "--namespace", "support", "--replace"), 0)
	if w.settings()[envfile.Namespace] != "support" {
		t.Error("--replace did not replace")
	}
}

func TestInitRefusesBeforeMakingAKey(t *testing.T) {
	git := func(w *world, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", w.dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	tests := []struct {
		name  string
		setup func(*world)
		args  []string
		exit  int
		text  string
	}{
		{"git would track the file", func(w *world) { git(w, "init", "-q") }, []string{"--namespace", "support"}, exitChoose, ".gitignore"},
		{"git already tracks an ignored file", func(w *world) {
			git(w, "init", "-q")
			_ = os.WriteFile(filepath.Join(w.dir, ".gitignore"), []byte(".env*\n"), 0o644)
			_ = os.WriteFile(w.file(), []byte("A=1\n"), 0o644)
			git(w, "add", "-f", ".env.local")
		}, []string{"--namespace", "support"}, exitChoose, "git would track"},
		{"the file is a link", func(w *world) { _ = os.Symlink("elsewhere", w.file()) }, []string{"--namespace", "support"}, exitFailed, "ordinary file"},
		{"no namespace", nil, nil, exitChoose, "support"},
		{"new namespace without its size", nil, []string{"--namespace", "new"}, exitChoose, "--dims"},
		{"production", nil, []string{"--namespace", "support", "--instance", "live"}, exitForbidden, "console"},
		{"unknown instance", nil, []string{"--namespace", "support", "--instance", "nope"}, exitChoose, "nope"},
		{"instance still starting", func(w *world) { w.instances[0]["status"] = "provisioning" }, []string{"--namespace", "support"}, exitFailed, "not running"},
		{"several instances", func(w *world) {
			w.instances = append(w.instances, instanceRow("i-3", "app", "NONPROD", "provisioned"))
		}, []string{"--namespace", "support", "--instance", "app"}, exitChoose, "i-3"},
		{"no instances", func(w *world) { w.instances = nil }, []string{"--namespace", "support"}, exitChoose, "instances create"},
		{"expiry too long", nil, []string{"--namespace", "support", "--expires", "91"}, exitUsage, "90"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t).signIn()
			if tt.setup != nil {
				tt.setup(w)
			}
			r := w.run(append([]string{"init", "--json"}, tt.args...)...)
			want(t, r, tt.exit, tt.text)
			if len(w.keys) != 0 || slices.Contains(w.calls, "CreateKey") {
				t.Error("a key was made")
			}
			if r.out != "" || !json.Valid([]byte(r.errOut)) {
				t.Errorf("not one JSON error:\n%s%s", r.out, r.errOut)
			}
		})
	}

	t.Run("an ignored file is fine", func(t *testing.T) {
		w := newWorld(t).signIn()
		git(w, "init", "-q")
		_ = os.WriteFile(filepath.Join(w.dir, ".gitignore"), []byte(".env*\n"), 0o644)
		want(t, w.run("init", "--namespace", "support"), 0)
	})
}

func TestUnsavedKeyIsRevoked(t *testing.T) {
	w := newWorld(t).signIn()
	sub := filepath.Join(w.dir, "sub")
	if err := os.Mkdir(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	want(t, w.run("keys", "create", "--namespace", "support", "--file", "sub/.env.local"), exitFailed, "revoked")
	if !slices.Contains(w.calls, "CreateKey") || len(w.keys) != 0 {
		t.Errorf("calls %v, live keys %v", w.calls, w.keys)
	}
}

func TestInitAsksAPerson(t *testing.T) {
	w := newWorld(t).signIn()
	w.instances = append(w.instances, instanceRow("i-3", "other", "NONPROD", "provisioned"))
	want(t, w.answer("9\n2\n1\n", true, "init"), 0, "Which instance?", "Which namespace?")
	if w.settings()[envfile.Addr] != "other.example.test:7474" {
		t.Errorf("connected to %v", w.settings()[envfile.Addr])
	}
}

func TestConnectionThatNeverWorks(t *testing.T) {
	w := newWorld(t).signIn()
	w.pingErrs = 1000
	want(t, w.run("init", "--namespace", "support"), exitConnect, "arbordb init")
	if w.settings()[envfile.APIKey] == "" {
		t.Error("the key was lost")
	}
}

func TestInstancesCreateWaits(t *testing.T) {
	w := newWorld(t).signIn()
	step := 0
	w.onSleep = func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		switch step++; step {
		case 2:
			w.instances = append(w.instances, instanceRow("i-9", "fresh", "NONPROD", "provisioning"))
		case 4:
			w.instances[2] = instanceRow("i-9", "fresh", "NONPROD", "provisioned")
		}
	}
	want(t, w.run("instances", "create", "--name", "fresh app", "--class", "dev", "--team", "acme"), 0, "fresh is running")
	if len(w.opened) != 1 || w.opened[0] != "https://console.arbordb.io/t/acme/instances/new?class=dev&environment=nonprod&name=fresh+app" {
		t.Errorf("opened %v", w.opened)
	}
	w.onSleep = nil
	want(t, w.run("instances", "create", "--timeout", "1m"), exitFailed, "no new instance")
	want(t, w.run("instances", "create", "--no-wait", "--json"), 0, `"url"`)
}

func TestTeam(t *testing.T) {
	w := newWorld(t).signIn()
	want(t, w.run("instances", "list", "--team", "acme"), 0, "app", "running")
	if w.teams[len(w.teams)-1] != "t-2" {
		t.Errorf("teams %v", w.teams)
	}
	want(t, w.run("instances", "list", "--team", "nope"), exitChoose, "whoami")
}

func TestKeys(t *testing.T) {
	w := newWorld(t).signIn()
	want(t, w.run("keys", "create", "--namespace", "support"), 0, ".env.local")
	want(t, w.run("keys", "create", "--namespace", "support"), exitChoose, "already has an API key")
	var id string
	for id = range w.keys {
	}
	want(t, w.run("keys", "list", "--instance", "app"), 0, id, "support")
	want(t, w.run("keys", "revoke", id), exitChoose, "--yes")
	want(t, w.answer("n\n", true, "keys", "revoke", id), exitFailed)
	if len(w.keys) != 1 {
		t.Fatal("revoked without a yes")
	}
	want(t, w.run("keys", "revoke", id, "--yes"), 0)
	if len(w.keys) != 0 {
		t.Error("not revoked")
	}
}

func TestConsoleRefusals(t *testing.T) {
	w := newWorld(t).signIn()
	w.refuse["CreateKey"] = [2]string{"FORBIDDEN", "forbidden"}
	want(t, w.run("init", "--namespace", "support", "--json"), exitForbidden, `"code":"forbidden"`)
	w.refuse["CreateKey"] = [2]string{"CONSOLE_ONLY", "this can only be done in the console"}
	want(t, w.run("init", "--namespace", "support"), exitForbidden, "Open https://console.arbordb.io")
	w.refuse["Instances"] = [2]string{"INTERNAL", "bad \x1b[31mtext"}
	if r := w.run("instances", "list"); r.code != exitFailed || strings.Contains(r.errOut, "\x1b") {
		t.Errorf("got %+v", r)
	}
}

func TestQuery(t *testing.T) {
	w := newWorld(t)
	want(t, w.run("query", `search text "a"`), exitChoose, "arbordb init")
	file := "ARBOR_ADDR=file.test:7474\nARBOR_API_KEY=file-key\nARBOR_NAMESPACE=support\n"
	if err := os.WriteFile(w.file(), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	w.mock.SearchFunc = func(context.Context, *arbor.SearchRequest) (*arbor.SearchResult, error) {
		return &arbor.SearchResult{Hits: []arbor.SearchHit{{Score: 1.5, RefType: "ticket", RefID: []byte("t-1\x1b[2J")}}}, nil
	}
	w.mock.RecallFunc = func(_ context.Context, r *arbor.RecallRequest) (*arbor.RecallResult, error) {
		if string(r.Cues[0].Ref.ID) != "t-9" {
			t.Errorf("cue %+v", r.Cues[0])
		}
		return &arbor.RecallResult{Learning: arbor.RecallLearning{Outcome: arbor.LearningApplied}, Hits: []arbor.RecallHit{{Learned: true, RefType: "doc", RefID: []byte("d-1")}}}, nil
	}
	w.mock.PredictShareFunc = func(context.Context, *arbor.PredictShareRequest) (*arbor.PredictShareResult, error) {
		return &arbor.PredictShareResult{Status: arbor.PredictAnswered, Hits: []arbor.PredictShareHit{{RefType: "doc", RefID: []byte("d-1"), Chance: .75, BestGuess: true}}}, nil
	}

	if r := w.run("query", `search text "failed charge" limit 5`); r.code != 0 || !strings.Contains(r.out, "0x742d31") || strings.Contains(r.out, "\x1b") {
		t.Errorf("got %+v", r)
	}
	want(t, w.run("query", "recall cue ref ticket $id", "--var", "id=t-9"), 0, "d-1", "learned")
	want(t, w.run("query", `predict cue ref ticket "t-9"`), 0, "CHANCE", "0.750  best guess")
	want(t, w.answer(`predict cue ref ticket "t-9"`, false, "query", "--json"), 0, `"chance": 0.75`, `"best_guess": true`)
	want(t, w.answer("search text \"a\"\nnonsense\nexit\n", true, "query"), 0, "arql>", "SCORE", "Error:")

	calls := len(w.dials)
	want(t, w.run("query", "recall cue ref ticket $id"), exitUsage, "$id", "--var id=")
	want(t, w.run("query", `recall cue "a" episode new`), exitForbidden, "only reads")
	want(t, w.run("query", `recall cue "a" episode 7`), exitForbidden, "only reads")
	want(t, w.run("query", `search text "a" episode 7`), exitForbidden, "only reads")
	want(t, w.run("query", `delete ref ticket "t-1"`), exitUsage)
	want(t, w.run("query", ""), exitUsage)
	if len(w.dials) != calls {
		t.Error("a refused query connected")
	}

	// A key from the environment never goes to an address from a file.
	w.env["ARBOR_API_KEY"] = "env-key"
	want(t, w.run("query", `search text "a"`), exitChoose, "ARBOR_ADDR")
	if len(w.dials) != calls {
		t.Error("mixed two sources of settings")
	}
	delete(w.env, "ARBOR_API_KEY")
	w.env["ARBORDB_PLAINTEXT"] = "1"
	want(t, w.run("query", `search text "a"`), exitUsage, "this computer")
}

func TestWrongUse(t *testing.T) {
	w := newWorld(t)
	want(t, w.run("init", "--json", "--nope"), exitUsage, `"code":"usage"`)
	want(t, w.run("keys", "revoke"), exitUsage)
	want(t, w.run("nonsense"), exitUsage)
	w.env["ARBORDB_API_URL"] = "http://evil.test"
	want(t, w.run("whoami"), exitUsage, "https")
}
