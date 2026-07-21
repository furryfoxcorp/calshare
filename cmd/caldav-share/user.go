package main

import (
	"fmt"

	"github.com/furryfoxcorp/calshare/internal/account"
	"github.com/furryfoxcorp/calshare/internal/storage"
	"github.com/spf13/cobra"
)

func newUserCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "user", Short: "Manage user accounts"}

	cmd.AddCommand(&cobra.Command{
		Use:   "deactivate <email>",
		Short: "Deactivate a user (reversible)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd, func(db *storage.DB) error {
				u, err := db.UserByEmail(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				if err := account.New(db, nil, nil).Deactivate(cmd.Context(), u, false); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s deactivated\n", u.Email)
				return nil
			})
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "restore <email>",
		Short: "Restore a deactivated user",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd, func(db *storage.DB) error {
				u, err := db.UserByEmail(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				if err := account.New(db, nil, nil).Restore(cmd.Context(), u); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s restored\n", u.Email)
				return nil
			})
		},
	})

	var yes bool
	purge := &cobra.Command{
		Use:   "purge <email>",
		Short: "Permanently delete a user and all their data",
		Long: `Permanently delete a user and all their data: calendars, events, views, and
share links. This is irreversible and requires --yes to confirm.

The CLI runs account.Purge with no scheduler attached, so it does not send
CANCEL notices to attendees of the target's organized events. This differs
from the web admin purge, which does send CANCELs before deleting. Use the
CLI purge as the break-glass path when the web admin UI is unavailable, or
when you deliberately do not want attendee notifications sent.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd, func(db *storage.DB) error {
				u, err := db.UserByEmail(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				if !yes {
					fmt.Fprintf(cmd.OutOrStdout(),
						"Refusing to purge %s without --yes. This permanently deletes their calendars, events, views, and share links.\n", u.Email)
					return fmt.Errorf("confirmation required")
				}
				// A nil actor means the operator via CLI; the self-purge guard is
				// for the web admin acting on their own account, not the CLI.
				if err := account.New(db, nil, nil).Purge(cmd.Context(), u, nil); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s purged\n", u.Email)
				return nil
			})
		},
	}
	purge.Flags().BoolVar(&yes, "yes", false, "confirm the irreversible purge")
	cmd.AddCommand(purge)

	var onlyDeactivated bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List users",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withDB(cmd, func(db *storage.DB) error {
				users, err := db.AllUsers(cmd.Context())
				if err != nil {
					return err
				}
				for _, u := range users {
					if onlyDeactivated && u.DeactivatedAt == nil {
						continue
					}
					state := "active"
					if u.DeactivatedAt != nil {
						state = "deactivated"
						if u.PurgeAfter != nil {
							state = fmt.Sprintf("deactivated, purge after %s", u.PurgeAfter.Format("2006-01-02"))
						}
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", u.Email, state)
				}
				return nil
			})
		},
	}
	list.Flags().BoolVar(&onlyDeactivated, "deactivated", false, "only deactivated users")
	cmd.AddCommand(list)

	return cmd
}
