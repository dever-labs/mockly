package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/config"
)

func scenarioCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scenario",
		Short: "Manage test scenarios on a running Mockly instance",
	}
	cmd.AddCommand(scenarioListCmd(), scenarioActivateCmd(), scenarioDeactivateCmd(), scenarioActiveCmd())
	return cmd
}

func scenarioListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all defined scenarios",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, _ := config.Load(cfgFile)
			resp, err := http.Get(fmt.Sprintf("http://localhost:%d/api/scenarios", cfg.Mockly.API.Port))
			if err != nil {
				return fmt.Errorf("could not reach Mockly API (is it running?): %w", err)
			}
			defer resp.Body.Close() //nolint:errcheck
			printResponse(resp)
			return nil
		},
	}
}

func scenarioActiveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "active",
		Short: "Show currently active scenarios",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, _ := config.Load(cfgFile)
			resp, err := http.Get(fmt.Sprintf("http://localhost:%d/api/scenarios/active", cfg.Mockly.API.Port))
			if err != nil {
				return fmt.Errorf("could not reach Mockly API (is it running?): %w", err)
			}
			defer resp.Body.Close() //nolint:errcheck
			printResponse(resp)
			return nil
		},
	}
}

// scenarioActivationURL is the management API endpoint that activates (POST)
// or deactivates (DELETE) a scenario. A scenario of the local config is
// addressed by its id alone; a pack's needs the pack ("host/namespace/name",
// as `mockly scenario list` shows it in "source"), passed as ?pack=.
func scenarioActivationURL(port int, id, pack string) string {
	u := fmt.Sprintf("http://localhost:%d/api/scenarios/%s/activate", port, url.PathEscape(id))
	if pack != "" {
		u += "?pack=" + url.QueryEscape(pack)
	}
	return u
}

// scenarioAPIError turns a non-2xx answer of the scenario endpoints into an
// error carrying the API's own message, which says where a scenario that
// was not found does exist.
func scenarioAPIError(resp *http.Response, id string) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	var body struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error == "" {
		body.Error = resp.Status
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("scenario %q not found: %s", id, body.Error)
	}
	return fmt.Errorf("scenario %q: %s", id, body.Error)
}

const scenarioPackFlagHelp = `the pack the scenario comes from, as host/namespace/name (the "source" shown by "mockly scenario list"); without it the scenario of your own config is meant`

func scenarioActivateCmd() *cobra.Command {
	var pack string
	cmd := &cobra.Command{
		Use:   "activate <id>",
		Short: "Activate a scenario by ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, _ := config.Load(cfgFile)
			resp, err := http.Post(scenarioActivationURL(cfg.Mockly.API.Port, args[0], pack), "application/json", nil) // #nosec G107 -- URL constructed from trusted config
			if err != nil {
				return fmt.Errorf("could not reach Mockly API (is it running?): %w", err)
			}
			defer resp.Body.Close() //nolint:errcheck
			if err := scenarioAPIError(resp, args[0]); err != nil {
				return err
			}
			fmt.Printf("Scenario %q activated.\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&pack, "pack", "", scenarioPackFlagHelp)
	return cmd
}

func scenarioDeactivateCmd() *cobra.Command {
	var pack string
	cmd := &cobra.Command{
		Use:   "deactivate <id>",
		Short: "Deactivate a scenario by ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, _ := config.Load(cfgFile)
			req, _ := http.NewRequest(http.MethodDelete, scenarioActivationURL(cfg.Mockly.API.Port, args[0], pack), nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return fmt.Errorf("could not reach Mockly API (is it running?): %w", err)
			}
			defer resp.Body.Close() //nolint:errcheck
			if err := scenarioAPIError(resp, args[0]); err != nil {
				return err
			}
			fmt.Printf("Scenario %q deactivated.\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&pack, "pack", "", scenarioPackFlagHelp)
	return cmd
}
