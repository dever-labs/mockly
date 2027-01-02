package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/config"
)

func applyCmd() *cobra.Command {
	var applyFile string
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Apply a config file to a running Mockly instance",
		Long: `Send the HTTP mocks of a config file to a running Mockly instance through its
management API.

Only the file's own HTTP mocks are applied. Mock packs declared under packs:
are not: a pack's mocks belong to the listeners, path prefix and id overrides
the merge gives them at startup, which a mock-by-mock upload cannot
reproduce. A running instance takes its packs from "mockly start" — restart
it, or run it as "mockly start --watch", to pick up a changed packs: list.
If the file declares packs, apply says so and carries on with the file's own
mocks.

Every mock is sent, also after one fails; each failure is printed, and the
command exits 1 if any mock could not be applied.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadResolvedConfig(applyFile)
			if err != nil {
				return err
			}
			if n := len(cfg.Packs); n > 0 {
				fmt.Fprintf(os.Stderr, "warn: %s declares %d pack(s); `mockly apply` sends only the file's own HTTP mocks — packs are merged by `mockly start` (restart it, or use --watch)\n", applyFile, n)
			}
			api, err := newMgmtAPI(cfg)
			if err != nil {
				return err
			}

			// Every mock is tried; each failure is reported, and any makes
			// the command fail.
			var mocks []config.HTTPMock
			if cfg.Protocols.HTTP != nil {
				mocks = cfg.Protocols.HTTP.Mocks
			}
			failed := 0
			for _, m := range mocks {
				if err := api.postJSON("/api/mocks/http", m); err != nil {
					failed++
					fmt.Fprintf(os.Stderr, "error: mock %q: %v\n", m.ID, err)
				}
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d mock(s) could not be applied", failed, len(mocks))
			}
			fmt.Println("Config applied.")
			return nil
		},
	}
	cmd.Flags().StringVarP(&applyFile, "config", "f", "mockly.yaml", "Config file to apply")
	return addInsecureFlag(cmd)
}
