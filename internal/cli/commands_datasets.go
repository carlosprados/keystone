package cli

import (
	"net/http"

	"github.com/spf13/cobra"
)

func datasetCommands() []*cobra.Command {
	return []*cobra.Command{
		datasetsCommand(),
		refreshDatasetsCommand(),
	}
}

func datasetsCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "datasets",
		Short:   "List datasets with the version each serves and how old it is",
		GroupID: groupDatasets,
		Args:    cobra.NoArgs,
		Long: `List every refreshable dataset: the version it is serving, when that was
published and last refreshed, the result of the last refresh, and how old the
data is.

stale means the data has passed its max_age: the component still answers, from
old data. ageUnknown means the device's clock cannot be trusted, so no age is
reported rather than a made-up one.

` + apiNote(http.MethodGet, "/v1/datasets"),
		Example: `  keystonectl datasets

  # One line per dataset
  keystonectl datasets | jq -r '.[] | "\(.name) \(.version) age=\(.ageSeconds)s stale=\(.stale)"'`,
		RunE: runs(func(*cobra.Command, []string) error {
			return request(http.MethodGet, agentAddr+"/v1/datasets", nil)
		}),
	}
}

func refreshDatasetsCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "refresh-datasets",
		Short:   "Check every dataset for a new version now",
		GroupID: groupDatasets,
		Args:    cobra.NoArgs,
		Long: `Check every dataset for a new version now, instead of waiting for its
refresh interval: for the day a vulnerability feed cannot wait until tonight.

Nothing is relaxed for it. Each new version still has to pass signature
verification and the anti-replay rule, and a component that does not survive
the reload gets the previous version back. Prints the datasets as they stand
afterwards.

` + apiNote(http.MethodPost, "/v1/datasets:refresh"),
		Example: `  keystonectl refresh-datasets

  # On a device, over SSH
  keystonectl --ssh ops@edge-001 refresh-datasets`,
		RunE: runs(func(*cobra.Command, []string) error {
			return request(http.MethodPost, agentAddr+"/v1/datasets:refresh", nil)
		}),
	}
}
