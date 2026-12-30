package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"time"

	arbor "github.com/arbordb-io/go-sdk"
	"github.com/spf13/cobra"

	"github.com/arbordb-io/cli/internal/arql"
	"github.com/arbordb-io/cli/internal/auth"
	"github.com/arbordb-io/cli/internal/envfile"
)

func (a *app) path(file string) string {
	if filepath.IsAbs(file) {
		return file
	}
	return filepath.Join(a.dir, file)
}

func (a *app) initCmd() *cobra.Command {
	o := connectOptions{createNamespace: true}
	c := &cobra.Command{
		Use:   "init",
		Short: "Connect the project in this folder to ArborDB",
		Long: `Connect the project in this folder to ArborDB.

This picks a non-production instance and a namespace, creating the namespace if it is
new, makes an API key for that namespace only, saves ARBOR_ADDR, ARBOR_API_KEY and
ARBOR_NAMESPACE to .env.local, and checks that the connection works.

Run it again in a project that already has a key to check the connection.`,
		Example: "  arbordb init --instance my-app --namespace support --dims 1536",
		Args:    usage(cobra.NoArgs),
		RunE: func(c *cobra.Command, _ []string) error {
			ctx := c.Context()
			have, err := envfile.Read(a.path(o.file))
			if err != nil {
				return err
			}
			out := struct {
				connected
				Created   bool   `json:"created"`
				Connected bool   `json:"connected"`
				Docs      string `json:"docs"`
			}{Docs: docsURL}
			if have[envfile.APIKey] != "" && !o.replace {
				if o.instance != "" || o.namespace != "" && o.namespace != have[envfile.Namespace] {
					return fail(exitChoose, "already_configured", "Pass --replace to put a new key there. The old key is not revoked.", "%s already has an API key", o.file)
				}
				if have[envfile.Addr] == "" || have[envfile.Namespace] == "" {
					return fail(exitChoose, "already_configured", "Add the missing settings, or pass --replace to make a new key. The old key is not revoked.",
						"%s has an API key but not both %s and %s", o.file, envfile.Addr, envfile.Namespace)
				}
				out.connected = connected{Namespace: have[envfile.Namespace], Address: have[envfile.Addr], File: o.file, Settings: []string{envfile.Addr, envfile.APIKey, envfile.Namespace}}
			} else {
				if out.connected, err = a.connect(ctx, o); err != nil {
					return err
				}
				out.Created = true
				a.note("Saved a new API key to %s. It expires on %s.", o.file, out.ExpiresAt.Local().Format(time.DateOnly))
				have, err = envfile.Read(a.path(o.file))
				if err != nil {
					return err
				}
			}
			if err := a.checkConnection(ctx, have, out.Created); err != nil {
				return err
			}
			out.Connected = true
			return a.print(out, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "Connected to %s, namespace %s.\nYour settings are in %s. Next: %s\n", arql.Clean(out.Address), arql.Clean(out.Namespace), out.File, docsURL)
				return err
			})
		},
	}
	o.flags(c)
	c.Flags().StringVar(&o.instance, "instance", "", instanceHelp)
	c.Flags().IntVar(&o.dims, "dims", 0, dimsHelp+" (new namespaces)")
	c.Flags().BoolVar(&o.requireIsolation, "require-isolation", false, isolationHelp+" (new namespaces)")
	return c
}

// checkConnection connects and pings. An instance learns of a new key a little after it is
// made, so fresh keeps trying for a minute.
func (a *app) checkConnection(ctx context.Context, settings map[string]string, fresh bool) error {
	attempts := 1
	if fresh {
		attempts = 20
		a.note("Checking the connection.")
	}
	var err error
	for n := range attempts {
		if n > 0 {
			if serr := a.sleep(ctx, 3*time.Second); serr != nil {
				return serr
			}
		}
		var client arbor.Client
		if client, err = a.open(ctx, settings); err != nil {
			var f *failure
			if errors.As(err, &f) && f.exit != exitConnect {
				return err
			}
			continue
		}
		err = client.Ping(ctx)
		_ = client.Close()
		if err == nil {
			return nil
		}
		err = unreachable(err)
	}
	return err
}

func unreachable(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	return fail(exitConnect, "connection_failed", "Check the project's settings with: arbordb init", "the database didn't accept the connection: %v", err)
}

// open connects with one source's settings.
func (a *app) open(ctx context.Context, s map[string]string) (arbor.Client, error) {
	for _, name := range []string{envfile.Addr, envfile.APIKey, envfile.Namespace} {
		if s[name] == "" {
			return nil, fail(exitChoose, "not_connected", "Connect this project with: arbordb init", "%s is not set", name)
		}
	}
	cfg := arbor.Config{Addr: s[envfile.Addr], Token: s[envfile.APIKey], Namespace: s[envfile.Namespace], MaxConns: 1}
	// For a database on this computer only; the key is never sent anywhere else unencrypted.
	if a.getenv("ARBORDB_PLAINTEXT") == "1" {
		host, _, err := net.SplitHostPort(cfg.Addr)
		if err != nil || !auth.Loopback(host) {
			return nil, fail(exitUsage, "usage", "", "ARBORDB_PLAINTEXT only works with a database on this computer")
		}
		cfg.Plaintext = true
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client, err := a.dial(ctx, cfg)
	if err != nil {
		return nil, unreachable(err)
	}
	return client, nil
}

// settings returns the connection's settings, all from the environment or all from the
// file: a key from one is never sent to an address from the other.
func (a *app) settings(file string) (map[string]string, error) {
	if a.getenv(envfile.APIKey) != "" {
		out := map[string]string{}
		for _, name := range []string{envfile.Addr, envfile.APIKey, envfile.Namespace} {
			out[name] = a.getenv(name)
		}
		return out, nil
	}
	return envfile.Read(a.path(file))
}

func (a *app) queryCmd() *cobra.Command {
	var file, namespace string
	var vars []string
	c := &cobra.Command{
		Use:   "query [arql]",
		Short: "Run a read-only ARQL query",
		Long: `Run a read-only ARQL query: search, recall or predict.

It connects with the project's ARBOR_ADDR, ARBOR_API_KEY and ARBOR_NAMESPACE, from the
environment or .env.local. Results are references to your own records. With no query
it reads one from standard input, or opens a prompt.`,
		Example: `  arbordb query 'search text "failed charge" limit 5'
  arbordb query 'recall cue ref ticket $id' --var id=t-1001`,
		Args: usage(cobra.MaximumNArgs(1)),
		RunE: func(c *cobra.Command, args []string) error {
			ctx := c.Context()
			values := map[string]string{}
			for _, v := range vars {
				name, value, ok := strings.Cut(v, "=")
				if name = strings.TrimPrefix(name, "$"); !ok || name == "" {
					return fail(exitUsage, "usage", "", "--var must look like name=value")
				}
				values[name] = value
			}
			var text string
			prompt := len(args) == 0 && a.canAsk()
			switch {
			case len(args) == 1:
				text = args[0]
			case !prompt && a.interactive:
				return fail(exitUsage, "usage", "", "--json needs a query")
			case !prompt:
				raw, err := io.ReadAll(io.LimitReader(a.in, 1<<20))
				if err != nil {
					return err
				}
				text = string(raw)
			}
			var q arbor.Query
			if !prompt {
				var err error
				if q, err = parse(text, values); err != nil {
					return err
				}
			}
			settings, err := a.settings(file)
			if err != nil {
				return err
			}
			if namespace != "" {
				settings[envfile.Namespace] = namespace
			}
			client, err := a.open(ctx, settings)
			if err != nil {
				return err
			}
			defer client.Close()
			if prompt {
				return a.repl(ctx, client, settings[envfile.Namespace], values)
			}
			r, err := arql.Run(ctx, client, q)
			if err != nil {
				return queryFailed(err)
			}
			return a.print(r, func(w io.Writer) error { return arql.Print(w, r) })
		},
	}
	f := c.Flags()
	f.StringVar(&file, "file", ".env.local", "settings file to read")
	f.StringVar(&namespace, "namespace", "", "namespace to query (default: $ARBOR_NAMESPACE)")
	f.StringArrayVar(&vars, "var", nil, "value for a $name in the query, as name=value; repeatable")
	return c
}

func parse(text string, values map[string]string) (arbor.Query, error) {
	if strings.TrimSpace(text) == "" {
		return arbor.Query{}, fail(exitUsage, "usage", "See: arbordb query --help", "there is no query to run")
	}
	q, err := arql.Parse(text, values)
	if errors.Is(err, arql.ErrWrites) {
		return q, fail(exitForbidden, "read_only", "Use an ArborDB SDK to work with episodes: "+docsURL, "%v", err)
	}
	if err != nil {
		return q, fail(exitUsage, "invalid_query", "", "%v", err)
	}
	return q, nil
}

// queryFailed tells an answer that refuses the query from no answer.
func queryFailed(err error) error {
	var refused *arbor.ServerError
	if errors.As(err, &refused) {
		return fail(exitFailed, "query_refused", "", "%s", refused.Message)
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return fail(exitConnect, "connection_failed", "", "the query got no answer: %v", err)
}

func (a *app) repl(ctx context.Context, client arbor.Client, namespace string, values map[string]string) error {
	a.note("Connected to namespace %s. Queries only read. Type exit to leave.", namespace)
	for ctx.Err() == nil {
		text, err := a.ask("arql> ")
		if err != nil || text == "exit" || text == "quit" {
			return nil
		}
		if text == "" {
			continue
		}
		q, err := parse(text, values)
		if err == nil {
			var r arql.Result
			if r, err = arql.Run(ctx, client, q); err == nil {
				err = arql.Print(a.out, r)
			}
		}
		if err != nil {
			a.note("Error: %v", err)
		}
	}
	return nil
}
