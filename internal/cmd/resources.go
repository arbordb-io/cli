package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/arbordb-io/cli/internal/arql"
	"github.com/arbordb-io/cli/internal/console"
	"github.com/arbordb-io/cli/internal/envfile"
)

const (
	day         = 24 * time.Hour
	defaultLife = 30
	maxLife     = 90
	pollEvery   = 5 * time.Second
)

func table(w io.Writer, header string, n int, row func(int) []string) error {
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, header)
	for i := range n {
		cells := row(i)
		for j := range cells {
			cells[j] = arql.Clean(cells[j])
		}
		fmt.Fprintln(t, strings.Join(cells, "\t"))
	}
	return t.Flush()
}

func environment(i console.Instance) string {
	if i.Environment == console.EnvNonprod {
		return "non-production"
	}
	return "production"
}

func status(i console.Instance) string {
	if i.Status == console.StatusRunning {
		return "running"
	}
	return i.Status
}

type instanceJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Environment string `json:"environment"`
	Status      string `json:"status"`
	Class       string `json:"class"`
	Address     string `json:"address,omitempty"`
}

func describe(i console.Instance) instanceJSON {
	return instanceJSON{i.ID, i.Name, i.Slug, environment(i), status(i), i.Class, address(i)}
}

func (a *app) instancesCmd() *cobra.Command {
	ls := &cobra.Command{
		Use: "list", Short: "List your instances", Args: usage(cobra.NoArgs),
		RunE: func(c *cobra.Command, _ []string) error {
			api, err := a.api(c.Context())
			if err != nil {
				return err
			}
			all, err := api.Instances(c.Context())
			if err != nil {
				return err
			}
			out := make([]instanceJSON, len(all))
			for i := range all {
				out[i] = describe(all[i])
			}
			return a.print(map[string]any{"instances": out}, func(w io.Writer) error {
				if len(out) == 0 {
					_, err := fmt.Fprintln(w, "No instances yet. Create one with: arbordb instances create")
					return err
				}
				return table(w, "NAME\tENVIRONMENT\tSTATUS\tCLASS\tID", len(out), func(i int) []string {
					return []string{out[i].Name, out[i].Environment, out[i].Status, out[i].Class, out[i].ID}
				})
			})
		},
	}

	var name, class string
	var noBrowser, noWait bool
	var timeout time.Duration
	create := &cobra.Command{
		Use:   "create",
		Short: "Open the console's create page, then wait for the new instance",
		Long: `Open the console's create page with your choices filled in, then wait until the new
instance is running.

An instance costs money, so a person reviews the price and creates it in the browser.
This command can't create one by itself.`,
		Args: usage(cobra.NoArgs),
		RunE: func(c *cobra.Command, _ []string) error {
			ctx := c.Context()
			query := url.Values{"environment": {"nonprod"}}
			if name != "" {
				query.Set("name", name)
			}
			if class != "" {
				query.Set("class", class)
			}
			page, err := a.consoleURL(ctx, "/instances/new?"+query.Encode())
			if err != nil {
				return err
			}
			before, err := a.client.Instances(ctx)
			if err != nil {
				return err
			}
			a.note("Review the price and create the instance at %s", page)
			if !noBrowser {
				if err := a.openBrowser(page); err != nil {
					a.note("The browser didn't open; use the address above.")
				}
			}
			if noWait {
				return a.print(map[string]string{"url": page}, func(io.Writer) error { return nil })
			}
			made, err := a.waitForInstance(ctx, before, timeout)
			if err != nil {
				return err
			}
			return a.print(map[string]any{"instance": describe(made)}, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "%s is running. Connect a project to it with: arbordb init --instance %s\n", arql.Clean(made.Name), made.ID)
				return err
			})
		},
	}
	f := create.Flags()
	f.StringVar(&name, "name", "", "name to fill in")
	f.StringVar(&class, "class", "", "instance class to fill in, such as dev")
	f.BoolVar(&noBrowser, "no-browser", false, "only show the address; don't open it")
	f.BoolVar(&noWait, "no-wait", false, "don't wait for the instance")
	f.DurationVar(&timeout, "timeout", 20*time.Minute, "how long to wait")
	return group("instances", "List and create instances", ls, create)
}

// waitForInstance waits for an instance that is not in before to be running.
func (a *app) waitForInstance(ctx context.Context, before []console.Instance, timeout time.Duration) (console.Instance, error) {
	known := map[string]bool{}
	for _, i := range before {
		known[i.ID] = true
	}
	var waiting string
	for waited := time.Duration(0); waited < timeout; waited += pollEvery {
		if err := a.sleep(ctx, pollEvery); err != nil {
			return console.Instance{}, err
		}
		all, err := a.client.Instances(ctx)
		if err != nil {
			if fatal(err) {
				return console.Instance{}, err
			}
			continue
		}
		for _, i := range all {
			if known[i.ID] {
				continue
			}
			switch i.Status {
			case console.StatusRunning:
				return i, nil
			case console.StatusFailed:
				return console.Instance{}, fail(exitFailed, "instance_failed", "See it in the console: "+defaultConsole, "%s could not be started", i.Name)
			}
			if waiting != i.ID {
				waiting = i.ID
				a.note("%s is being created. This takes a few minutes.", i.Name)
			}
		}
	}
	return console.Instance{}, fail(exitFailed, "timeout", "Check with: arbordb instances list", "no new instance was running after %s", timeout)
}

// fatal reports whether trying again can't help.
func fatal(err error) bool {
	var refused *console.Error
	return errors.As(err, &refused) || explain(err).exit == exitSignIn || errors.Is(err, context.Canceled)
}

func address(i console.Instance) string {
	if i.Hostname == "" {
		return ""
	}
	return i.Hostname + ":" + databasePort
}

// pickInstance finds the instance named by want (its ID, slug or name). With no want it
// takes the only one that fits, or asks. nonprod limits it to those the tool may change.
func (a *app) pickInstance(ctx context.Context, want string, nonprod bool) (console.Instance, error) {
	api, err := a.api(ctx)
	if err != nil {
		return console.Instance{}, err
	}
	all, err := api.Instances(ctx)
	if err != nil {
		return console.Instance{}, err
	}
	production := false
	fits := slices.DeleteFunc(slices.Clone(all), func(i console.Instance) bool {
		if want != "" && i.ID != want && i.Slug != want && i.Name != want {
			return true
		}
		if nonprod && i.Environment != console.EnvNonprod {
			production = true
			return true
		}
		return false
	})
	switch {
	case len(fits) == 1:
		return fits[0], nil
	case len(fits) == 0 && production:
		return console.Instance{}, fail(exitForbidden, "production", "Make production changes in the console: "+defaultConsole,
			"arbordb only makes changes to non-production instances")
	case len(fits) == 0 && want != "":
		return console.Instance{}, fail(exitChoose, "instance_not_found", "See them with: arbordb instances list", "there is no instance called %q", want)
	case len(fits) == 0:
		return console.Instance{}, fail(exitChoose, "no_instances", "Create one with: arbordb instances create", "you have no instances yet")
	}
	labels := make([]string, len(fits))
	for i, f := range fits {
		labels[i] = fmt.Sprintf("%s (%s, %s) %s", f.Name, environment(f), status(f), f.ID)
	}
	if !a.canAsk() {
		return console.Instance{}, fail(exitChoose, "choose_instance", "Pass --instance with one of these IDs:\n  "+strings.Join(cleaned(labels), "\n  "), "more than one instance fits")
	}
	n, err := a.choose("Which instance?", labels)
	if err != nil {
		return console.Instance{}, err
	}
	return fits[n], nil
}

func cleaned(in []string) []string {
	out := make([]string, len(in))
	for i := range in {
		out[i] = arql.Clean(in[i])
	}
	return out
}

func (a *app) namespacesCmd() *cobra.Command {
	var instance string
	ls := &cobra.Command{
		Use: "list", Short: "List an instance's namespaces", Args: usage(cobra.NoArgs),
		RunE: func(c *cobra.Command, _ []string) error {
			in, err := a.pickInstance(c.Context(), instance, false)
			if err != nil {
				return err
			}
			all, err := a.client.Namespaces(c.Context(), in.ID)
			if err != nil {
				return err
			}
			return a.print(map[string]any{"namespaces": all}, func(w io.Writer) error {
				if len(all) == 0 {
					_, err := fmt.Fprintln(w, "No namespaces yet. Create one with: arbordb namespaces create")
					return err
				}
				return table(w, "NAME\tDIMENSIONS\tISOLATION\tID", len(all), func(i int) []string {
					return []string{all[i].Name, strconv.Itoa(all[i].Dims), isolation(all[i].RequireIsolation), all[i].ID}
				})
			})
		},
	}
	var dims int
	var requireIsolation bool
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a namespace in a non-production instance",
		Args:  usage(cobra.ExactArgs(1)),
		RunE: func(c *cobra.Command, args []string) error {
			if dims == 0 {
				return needDims(args[0])
			}
			in, err := a.pickInstance(c.Context(), instance, true)
			if err != nil {
				return err
			}
			ns, err := a.client.CreateNamespace(c.Context(), in.ID, args[0], dims, requireIsolation)
			if err != nil {
				return err
			}
			return a.print(map[string]any{"namespace": ns}, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "Created %s.\n", arql.Clean(ns.Name))
				return err
			})
		},
	}
	create.Flags().IntVar(&dims, "dims", 0, dimsHelp)
	create.Flags().BoolVar(&requireIsolation, "require-isolation", false, isolationHelp)
	g := group("namespaces", "List and create namespaces", ls, create)
	g.PersistentFlags().StringVar(&instance, "instance", "", instanceHelp)
	return g
}

const (
	instanceHelp  = "instance to use, by ID, slug or name"
	dimsHelp      = "length of your embedding model's vectors; can't be changed later"
	isolationHelp = "refuse requests that don't name an isolation key; can't be changed later"
)

func needDims(name string) error {
	return fail(exitChoose, "choose_dims", "Pass --dims with the length of your embedding model's vectors, such as --dims 1536. It can't be changed later.",
		"creating the namespace %q needs its vector length", name)
}

func isolation(required bool) string {
	if required {
		return "required"
	}
	return "optional"
}

func (a *app) keysCmd() *cobra.Command {
	var instance string
	ls := &cobra.Command{
		Use: "list", Short: "List an instance's API keys, without their secrets", Args: usage(cobra.NoArgs),
		RunE: func(c *cobra.Command, _ []string) error {
			in, err := a.pickInstance(c.Context(), instance, false)
			if err != nil {
				return err
			}
			all, err := a.client.Keys(c.Context(), in.ID)
			if err != nil {
				return err
			}
			type key struct {
				ID            string     `json:"id"`
				Status        string     `json:"status"`
				ExpiresAt     *time.Time `json:"expires_at"`
				AllNamespaces bool       `json:"all_namespaces"`
				Namespaces    []string   `json:"namespaces"`
			}
			out := make([]key, len(all))
			for i, k := range all {
				names := make([]string, len(k.Namespaces))
				for j, n := range k.Namespaces {
					names[j] = n.Name
				}
				out[i] = key{k.ID, strings.ToLower(k.Status), k.ExpiresAt, len(k.NamespaceIDs) == 0, names}
			}
			return a.print(map[string]any{"keys": out}, func(w io.Writer) error {
				if len(out) == 0 {
					_, err := fmt.Fprintln(w, "No API keys yet.")
					return err
				}
				return table(w, "ID\tSTATUS\tEXPIRES\tNAMESPACES", len(out), func(i int) []string {
					expires, reach := "never", strings.Join(out[i].Namespaces, ", ")
					if out[i].ExpiresAt != nil {
						expires = out[i].ExpiresAt.Local().Format(time.DateOnly)
					}
					if out[i].AllNamespaces {
						reach = "all"
					}
					return []string{out[i].ID, out[i].Status, expires, reach}
				})
			})
		},
	}

	var o connectOptions
	create := &cobra.Command{
		Use:   "create",
		Short: "Create an API key and save it to a settings file",
		Long:  "Create an API key for one namespace of a non-production instance and save it to a settings file.\nThe key is never printed.",
		Args:  usage(cobra.NoArgs),
		RunE: func(c *cobra.Command, _ []string) error {
			o.instance = instance
			if o.namespace == "" && !a.canAsk() {
				return fail(exitChoose, "choose_namespace", "Pass --namespace. See them with: arbordb namespaces list", "the key needs a namespace")
			}
			made, err := a.connect(c.Context(), o)
			if err != nil {
				return err
			}
			return a.print(made, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "Saved a new API key for %s to %s. It expires on %s.\n", arql.Clean(made.Namespace), made.File, made.ExpiresAt.Local().Format(time.DateOnly))
				return err
			})
		},
	}
	o.flags(create)

	var yes bool
	revoke := &cobra.Command{
		Use:   "revoke <key-id>",
		Short: "End an API key of a non-production instance for good",
		Args:  usage(cobra.ExactArgs(1)),
		RunE: func(c *cobra.Command, args []string) error {
			in, err := a.pickInstance(c.Context(), instance, true)
			if err != nil {
				return err
			}
			if !yes {
				if !a.canAsk() {
					return fail(exitChoose, "confirm", "Pass --yes to confirm.", "revoking a key can't be undone")
				}
				answer, err := a.ask(fmt.Sprintf("Revoke key %s? Anything using it stops working. [y/N] ", arql.Clean(args[0])))
				if err != nil {
					return err
				}
				if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
					return context.Canceled
				}
			}
			if err := a.client.RevokeKey(c.Context(), in.ID, args[0]); err != nil {
				return err
			}
			return a.print(map[string]string{"revoked": args[0]}, func(w io.Writer) error {
				_, err := fmt.Fprintln(w, "Revoked. The instance stops accepting the key shortly.")
				return err
			})
		},
	}
	revoke.Flags().BoolVar(&yes, "yes", false, "don't ask to confirm")

	g := group("keys", "List, create and revoke API keys", ls, create, revoke)
	g.PersistentFlags().StringVar(&instance, "instance", "", instanceHelp)
	return g
}

// connectOptions are the choices behind a new key.
type connectOptions struct {
	instance, namespace, file string
	dims, days                int
	requireIsolation          bool
	createNamespace           bool
	replace                   bool
}

func (o *connectOptions) flags(c *cobra.Command) {
	f := c.Flags()
	f.StringVar(&o.namespace, "namespace", "", "namespace the key may use")
	f.StringVar(&o.file, "file", ".env.local", "settings file to write; git must ignore it")
	f.IntVar(&o.days, "expires", defaultLife, "days until the key expires, 1 to 90")
	f.BoolVar(&o.replace, "replace", false, "replace the API key already in the file; the old key is not revoked")
}

// connected is a finished connection; it never holds the key.
type connected struct {
	Instance  string    `json:"instance"`
	Namespace string    `json:"namespace"`
	Address   string    `json:"address"`
	KeyID     string    `json:"key_id"`
	ExpiresAt time.Time `json:"expires_at"`
	File      string    `json:"file"`
	Settings  []string  `json:"settings"`
}

// connect creates a key and saves it, checking everything that could refuse the file first
// so that no key is made without a place to keep it.
func (a *app) connect(ctx context.Context, o connectOptions) (connected, error) {
	if o.days < 1 || o.days > maxLife {
		return connected{}, fail(exitUsage, "usage", "", "--expires must be between 1 and %d days", maxLife)
	}
	path := a.path(o.file)
	if err := a.checkFile(ctx, o.file, path); err != nil {
		return connected{}, err
	}
	have, err := envfile.Read(path)
	if err != nil {
		return connected{}, err
	}
	if have[envfile.APIKey] != "" && !o.replace {
		return connected{}, fail(exitChoose, "already_configured", "Pass --replace to put a new key there. The old key is not revoked.", "%s already has an API key", o.file)
	}

	in, err := a.pickInstance(ctx, o.instance, true)
	if err != nil {
		return connected{}, err
	}
	if in.Status != console.StatusRunning || address(in) == "" {
		return connected{}, fail(exitFailed, "not_running", "Check with: arbordb instances list", "%s is not running yet (%s)", in.Name, status(in))
	}
	ns, err := a.pickNamespace(ctx, in, o)
	if err != nil {
		return connected{}, err
	}
	key, err := a.client.CreateKey(ctx, in.ID, []string{ns.ID}, a.now().Add(time.Duration(o.days)*day))
	if err != nil {
		return connected{}, err
	}
	err = envfile.Write(path, []envfile.Setting{
		{Name: envfile.Addr, Value: address(in)},
		{Name: envfile.APIKey, Value: string(key.Secret)},
		{Name: envfile.Namespace, Value: ns.Name},
	})
	if err != nil {
		// Nobody has the key now, so end it, even when this command was interrupted.
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if rerr := a.client.RevokeKey(undo, in.ID, key.ID); rerr != nil {
			return connected{}, fail(exitFailed, "failed", "Revoke it with: arbordb keys revoke "+key.ID+" --instance "+in.ID, "the key was created but not saved: %v", err)
		}
		return connected{}, fmt.Errorf("%s can't be written, so the new key was revoked: %w", o.file, err)
	}
	out := connected{
		Instance: in.Name, Namespace: ns.Name, Address: address(in), KeyID: key.ID, File: o.file,
		ExpiresAt: a.now().Add(time.Duration(o.days) * day).UTC().Truncate(time.Second),
		Settings:  []string{envfile.Addr, envfile.APIKey, envfile.Namespace},
	}
	if key.ExpiresAt != nil {
		out.ExpiresAt = *key.ExpiresAt
	}
	return out, nil
}

func (a *app) checkFile(ctx context.Context, name, path string) error {
	err := envfile.CheckSafe(ctx, path)
	if errors.Is(err, envfile.ErrTracked) {
		return fail(exitChoose, "file_not_ignored", "Add "+name+" to .gitignore, or remove it from git, then try again.", "git would track %s, and an API key must not end up in git", name)
	}
	return err
}

func (a *app) pickNamespace(ctx context.Context, in console.Instance, o connectOptions) (console.Namespace, error) {
	all, err := a.client.Namespaces(ctx, in.ID)
	if err != nil {
		return console.Namespace{}, err
	}
	if o.namespace == "" {
		if !a.canAsk() || len(all) == 0 {
			names := "none yet"
			if len(all) > 0 {
				list := make([]string, len(all))
				for i := range all {
					list[i] = arql.Clean(all[i].Name)
				}
				names = strings.Join(list, ", ")
			}
			hint := "Pass --namespace. Existing namespaces: " + names
			if o.createNamespace {
				hint += "\nTo create one, pass a new name and --dims with the length of your embedding model's vectors."
			}
			return console.Namespace{}, fail(exitChoose, "choose_namespace", hint, "say which namespace to use")
		}
		labels := make([]string, len(all))
		for i := range all {
			labels[i] = all[i].Name
		}
		n, err := a.choose("Which namespace?", labels)
		if err != nil {
			return console.Namespace{}, err
		}
		return all[n], nil
	}
	for _, ns := range all {
		if ns.Name == o.namespace || ns.ID == o.namespace {
			return ns, nil
		}
	}
	if !o.createNamespace {
		return console.Namespace{}, fail(exitChoose, "namespace_not_found", "See them with: arbordb namespaces list", "there is no namespace called %q", o.namespace)
	}
	if o.dims == 0 {
		return console.Namespace{}, needDims(o.namespace)
	}
	a.note("Creating the namespace %s.", o.namespace)
	return a.client.CreateNamespace(ctx, in.ID, o.namespace, o.dims, o.requireIsolation)
}
