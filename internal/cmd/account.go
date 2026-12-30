package cmd

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/arbordb-io/cli/internal/arql"
	"github.com/arbordb-io/cli/internal/auth"
	"github.com/arbordb-io/cli/internal/console"
)

func (a *app) loginCmd() *cobra.Command {
	var noBrowser bool
	c := &cobra.Command{
		Use:   "login",
		Short: "Sign in through your browser",
		Long: `Sign in through your browser, with the same account as the console.

The command shows a code and waits up to five minutes for a person to approve it in
the browser. Check that the browser shows the same code before you approve.`,
		Args: usage(cobra.NoArgs),
		RunE: func(c *cobra.Command, _ []string) error {
			ctx := c.Context()
			src, err := a.session()
			if err != nil {
				return err
			}
			d, err := src.WorkOS.Start(ctx)
			if err != nil {
				return err
			}
			a.note("Your code is %s", d.UserCode)
			a.note("Approve it at %s", d.VerificationURL)
			if !noBrowser {
				if err := a.openBrowser(d.VerificationURL); err != nil {
					a.note("The browser didn't open; use the address above.")
				}
			}
			s, err := src.WorkOS.Wait(ctx, d)
			switch {
			case errors.Is(err, auth.ErrDenied), errors.Is(err, auth.ErrExpired):
				return fail(exitSignIn, "sign_in_required", "Try again with: arbordb login", "%v", err)
			case err != nil:
				return err
			}
			if err := src.Store.Save(s); err != nil {
				return err
			}
			return a.whoami(c)
		},
	}
	c.Flags().BoolVar(&noBrowser, "no-browser", false, "only show the address; don't open it")
	return c
}

func (a *app) logoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Remove your sign-in from this computer",
		Long:  "Remove your sign-in from this computer. API keys already saved in projects keep working; end them with: arbordb keys revoke",
		Args:  usage(cobra.NoArgs),
		RunE: func(*cobra.Command, []string) error {
			store, err := a.sessions()
			if err != nil {
				return err
			}
			if err := store.Delete(); err != nil {
				return err
			}
			return a.print(map[string]bool{"signed_out": true}, func(w io.Writer) error {
				_, err := fmt.Fprintln(w, "Signed out on this computer.")
				return err
			})
		},
	}
}

func (a *app) whoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show who is signed in, and your teams",
		Args:  usage(cobra.NoArgs),
		RunE:  func(c *cobra.Command, _ []string) error { return a.whoami(c) },
	}
}

func (a *app) whoami(c *cobra.Command) error {
	api, err := a.api(c.Context())
	if err != nil {
		return err
	}
	me, err := api.Me(c.Context())
	if err != nil {
		return err
	}
	type team struct {
		Slug   string `json:"slug"`
		Name   string `json:"name"`
		Role   string `json:"role"`
		Active bool   `json:"active"`
	}
	teams := make([]team, len(me.Teams))
	for i, t := range me.Teams {
		teams[i] = team{t.Slug, t.Name, t.Role, active(me, t)}
	}
	return a.print(map[string]any{"email": me.Email, "name": me.Name, "teams": teams}, func(w io.Writer) error {
		fmt.Fprintf(w, "Signed in as %s\n\n", arql.Clean(me.Email))
		return table(w, "TEAM\tNAME\tROLE\t", len(teams), func(i int) []string {
			mark := ""
			if teams[i].Active {
				mark = "in use"
			}
			return []string{teams[i].Slug, teams[i].Name, teams[i].Role, mark}
		})
	})
}

func active(me console.Me, t console.Team) bool { return me.Active != nil && me.Active.ID == t.ID }
