// Package cmd is the arbordb command line.
package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	arbor "github.com/arbordb-io/go-sdk"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/arbordb-io/cli/internal/arql"
	"github.com/arbordb-io/cli/internal/auth"
	"github.com/arbordb-io/cli/internal/console"
)

// Set at build time. clientID is the tool's sign-in application; it is public, not a secret.
// databasePort is only changed to test against a database on this computer.
var (
	version      = "dev"
	clientID     = ""
	databasePort = "7474"
)

// Exit codes. Scripts and agents depend on them, so they never change meaning.
const (
	exitOK = iota
	exitFailed
	exitUsage
	// exitSignIn: a person has to run arbordb login.
	exitSignIn
	// exitForbidden: the person's role doesn't allow it, or it can only be done in the console.
	exitForbidden
	// exitChoose: the command needs an option to know what to act on.
	exitChoose
	// exitConnect: the database didn't answer.
	exitConnect
)

// failure is an error with what a program needs to react to it.
type failure struct {
	exit    int
	code    string
	message string
	hint    string
}

func (f *failure) Error() string { return f.message }

func fail(exit int, code, hint, format string, args ...any) error {
	return &failure{exit: exit, code: code, hint: hint, message: fmt.Sprintf(format, args...)}
}

// app is one run of the tool; tests replace what reaches outside it.
type app struct {
	in          io.Reader
	out, errOut io.Writer
	// interactive is true when a person can answer questions.
	interactive bool
	getenv      func(string) string
	dir         string
	configDir   string
	store       auth.Store
	http        *http.Client
	openBrowser func(string) error
	dial        func(context.Context, arbor.Config) (arbor.Client, error)
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error

	json   bool
	team   string
	client *console.Client
	reader *bufio.Reader
}

const (
	defaultConsole = "https://console.arbordb.io"
	defaultAPI     = "https://console-api.arbordb.io"
	defaultAuth    = "https://api.workos.com"
	docsURL        = "https://docs.arbordb.io"
)

// Main runs the tool and returns its exit code.
func Main() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	a := &app{
		in: os.Stdin, out: os.Stdout, errOut: os.Stderr,
		interactive: term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())),
		getenv:      os.Getenv, dir: ".", configDir: filepath.Join(dir, "arbordb"),
		http: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		openBrowser: openBrowser, dial: arbor.NewClientContext, now: time.Now, sleep: sleep,
	}
	return a.run(ctx, os.Args[1:])
}

func (a *app) run(ctx context.Context, args []string) int {
	root := a.root()
	root.SetArgs(args)
	root.SetIn(a.in)
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return exitOK
	}
	f := explain(err)
	if a.json {
		_ = json.NewEncoder(a.errOut).Encode(map[string]any{"error": map[string]string{"code": f.code, "message": f.message, "hint": f.hint}})
		return f.exit
	}
	fmt.Fprintln(a.errOut, "Error: "+arql.Clean(f.message))
	if f.hint != "" {
		fmt.Fprintln(a.errOut, f.hint)
	}
	return f.exit
}

// explain turns any error into a failure with a stable code.
func explain(err error) *failure {
	var f *failure
	var refused *console.Error
	switch {
	case errors.As(err, &f):
		return f
	case errors.Is(err, context.Canceled):
		return &failure{exit: exitFailed, code: "canceled", message: "canceled"}
	case errors.Is(err, auth.ErrSignedOut), errors.Is(err, auth.ErrRejected), errors.Is(err, console.ErrUnauthenticated):
		return &failure{exit: exitSignIn, code: "sign_in_required", message: err.Error(), hint: "Sign in with: arbordb login"}
	case errors.As(err, &refused):
		out := &failure{exit: exitFailed, code: strings.ToLower(refused.Code), message: refused.Message}
		switch refused.Code {
		case "FORBIDDEN":
			out.exit, out.message = exitForbidden, "your role in this team doesn't allow that, or it needs the console"
			out.hint = "Ask an owner or admin of the team, or open " + defaultConsole
		case "CONSOLE_ONLY":
			out.exit, out.hint = exitForbidden, "Open "+defaultConsole
		case "":
			out.code = "console_error"
		}
		return out
	}
	return &failure{exit: exitFailed, code: "failed", message: err.Error()}
}

func (a *app) root() *cobra.Command {
	root := &cobra.Command{
		Use:   "arbordb",
		Short: "Set up and query ArborDB from the command line",
		Long: `Set up and query ArborDB from the command line.

Start with "arbordb login", then run "arbordb init" in your project: it creates an
API key and saves what your code needs to connect. API keys are never printed.

Exit codes: 0 done, 1 failed, 2 wrong use, 3 sign in first, 4 not allowed here,
5 say which one with an option, 6 the database didn't answer.`,
		Version:       version,
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          usage(cobra.NoArgs),
		RunE:          func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	root.CompletionOptions.HiddenDefaultCmd = true
	root.PersistentFlags().BoolVar(&a.json, "json", false, "print JSON, and never ask questions")
	root.PersistentFlags().StringVar(&a.team, "team", "", "team to act in, by its slug (default: your own, or $ARBORDB_TEAM)")
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		// Parsing stops at the bad option, so --json may not have been read yet.
		a.json = a.json || containsJSON(c.Flags().Args()) || containsJSON(os.Args)
		return fail(exitUsage, "usage", "See: "+c.CommandPath()+" --help", "%v", err)
	})
	root.AddCommand(a.loginCmd(), a.logoutCmd(), a.whoamiCmd(), a.initCmd(), a.instancesCmd(), a.namespacesCmd(), a.keysCmd(), a.queryCmd())
	return root
}

func containsJSON(args []string) bool {
	for _, s := range args {
		if s == "--json" || s == "--json=true" {
			return true
		}
	}
	return false
}

// usage reports a wrong number of arguments as wrong use.
func usage(check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(c *cobra.Command, args []string) error {
		if err := check(c, args); err != nil {
			return fail(exitUsage, "usage", "See: "+c.CommandPath()+" --help", "%v", err)
		}
		return nil
	}
}

func group(use, short string, cmds ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: usage(cobra.NoArgs), RunE: func(c *cobra.Command, _ []string) error { return c.Help() }}
	c.AddCommand(cmds...)
	return c
}

// setting reads an address from the environment. Anything but https must stay on this
// computer, since a sign-in is sent there.
func (a *app) setting(name, def string) (string, error) {
	v := a.getenv(name)
	if v == "" {
		return def, nil
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.Scheme != "https" && (u.Scheme != "http" || !auth.Loopback(u.Hostname())) {
		return "", fail(exitUsage, "usage", "", "%s must be an https address", name)
	}
	return strings.TrimRight(v, "/"), nil
}

func (a *app) workos() (*auth.WorkOS, error) {
	base, err := a.setting("ARBORDB_AUTH_URL", defaultAuth)
	if err != nil {
		return nil, err
	}
	id := clientID
	if v := a.getenv("ARBORDB_CLIENT_ID"); v != "" {
		id = v
	}
	if id == "" {
		return nil, fail(exitFailed, "not_configured", "", "this build of arbordb has no sign-in application")
	}
	return &auth.WorkOS{BaseURL: base, ClientID: id, HTTP: a.http, Sleep: a.sleep}, nil
}

// session returns where the sign-in is kept and renewed.
func (a *app) session() (*auth.Source, error) {
	w, err := a.workos()
	if err != nil {
		return nil, err
	}
	store, err := a.sessions()
	if err != nil {
		return nil, err
	}
	return &auth.Source{WorkOS: w, Store: store, LockPath: filepath.Join(a.configDir, "session.lock"), Now: a.now}, nil
}

func (a *app) sessions() (auth.Store, error) {
	if a.store != nil {
		return a.store, nil
	}
	api, err := a.setting("ARBORDB_API_URL", defaultAPI)
	if err != nil {
		return nil, err
	}
	return auth.Keychain{Account: api}, nil
}

// api returns the console client, acting in the chosen team.
func (a *app) api(ctx context.Context) (*console.Client, error) {
	if a.client != nil {
		return a.client, nil
	}
	src, err := a.session()
	if err != nil {
		return nil, err
	}
	base, err := a.setting("ARBORDB_API_URL", defaultAPI)
	if err != nil {
		return nil, err
	}
	c := &console.Client{URL: base + "/graphql", HTTP: a.http, Tokens: src, UserAgent: "arbordb-cli/" + version}
	team := a.team
	if team == "" {
		team = a.getenv("ARBORDB_TEAM")
	}
	if team != "" {
		me, err := c.Me(ctx)
		if err != nil {
			return nil, err
		}
		for _, t := range me.Teams {
			if t.Slug == team || t.ID == team {
				c.TeamID = t.ID
			}
		}
		if c.TeamID == "" {
			return nil, fail(exitChoose, "team_not_found", "See your teams with: arbordb whoami", "you are not in a team called %q", team)
		}
	}
	a.client = c
	return c, nil
}

// consoleURL is a page of the active team.
func (a *app) consoleURL(ctx context.Context, path string) (string, error) {
	base, err := a.setting("ARBORDB_CONSOLE_URL", defaultConsole)
	if err != nil {
		return "", err
	}
	c, err := a.api(ctx)
	if err != nil {
		return "", err
	}
	me, err := c.Me(ctx)
	if err != nil {
		return "", err
	}
	if me.Active == nil {
		return "", errors.New("the console did not say which team is active")
	}
	return base + "/t/" + url.PathEscape(me.Active.Slug) + path, nil
}

// print writes v as JSON, or calls text for a person.
func (a *app) print(v any, text func(io.Writer) error) error {
	if a.json {
		e := json.NewEncoder(a.out)
		e.SetIndent("", "  ")
		e.SetEscapeHTML(false)
		return e.Encode(v)
	}
	return text(a.out)
}

// note tells the person what is happening, apart from the command's output.
func (a *app) note(format string, args ...any) {
	fmt.Fprintln(a.errOut, arql.Clean(fmt.Sprintf(format, args...)))
}

func (a *app) canAsk() bool { return a.interactive && !a.json }

func (a *app) ask(question string) (string, error) {
	if a.reader == nil {
		a.reader = bufio.NewReader(a.in)
	}
	fmt.Fprint(a.errOut, question)
	s, err := a.reader.ReadString('\n')
	if err != nil && s == "" {
		return "", context.Canceled
	}
	return strings.TrimSpace(s), nil
}

// choose asks which option to use, by number.
func (a *app) choose(title string, options []string) (int, error) {
	a.note("%s", title)
	for i, o := range options {
		a.note("  %d. %s", i+1, o)
	}
	for {
		s, err := a.ask("Number: ")
		if err != nil {
			return 0, err
		}
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(options) {
			return n - 1, nil
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func openBrowser(address string) error {
	name, args := "xdg-open", []string{address}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", address}
	}
	return exec.Command(name, args...).Start()
}
