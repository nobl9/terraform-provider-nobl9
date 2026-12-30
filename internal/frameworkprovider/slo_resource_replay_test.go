package frameworkprovider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	resourceTest "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/nobl9/nobl9-go/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Terraform marks a new resource as tainted when Create returns an error together with a state,
// so a refused Replay must not end with an error.
func TestSLOResource_Create_replayResponse(t *testing.T) {
	t.Parallel()

	const connectionDropped = 0
	tests := map[string]struct {
		status   int
		body     string
		severity diag.Severity
		detail   string
	}{
		"accepted": {
			status:   http.StatusOK,
			severity: diag.SeverityWarning,
			detail:   "Data will be retrieved starting from",
		},
		"refused, data source without Replay support": {
			status:   http.StatusBadRequest,
			body:     "integration_does_not_support_replay",
			severity: diag.SeverityWarning,
			detail:   "The Data Source does not support Replay yet",
		},
		"refused, conflict": {
			status:   http.StatusConflict,
			body:     "replay is already in progress",
			severity: diag.SeverityWarning,
			detail:   "replay is already in progress",
		},
		"refused, unprocessable": {
			status:   http.StatusUnprocessableEntity,
			body:     "cannot run Replay",
			severity: diag.SeverityWarning,
			detail:   "cannot run Replay",
		},
		"unauthorized": {
			status:   http.StatusUnauthorized,
			body:     "unauthorized",
			severity: diag.SeverityError,
			detail:   "bad response (status: 401): unauthorized",
		},
		"forbidden": {
			status:   http.StatusForbidden,
			body:     "forbidden",
			severity: diag.SeverityError,
			detail:   "bad response (status: 403): forbidden",
		},
		"not found": {
			status:   http.StatusNotFound,
			body:     "not found",
			severity: diag.SeverityError,
			detail:   "bad response (status: 404): not found",
		},
		"too many requests": {
			status:   http.StatusTooManyRequests,
			body:     "slow down",
			severity: diag.SeverityError,
			detail:   "bad response (status: 429): slow down",
		},
		"internal error": {
			status:   http.StatusInternalServerError,
			body:     "internal error",
			severity: diag.SeverityError,
			detail:   "bad response (status: 500): internal error",
		},
		"unavailable": {
			status:   http.StatusServiceUnavailable,
			body:     "unavailable",
			severity: diag.SeverityError,
			detail:   "bad response (status: 503): unavailable",
		},
		"connection dropped": {
			status:   connectionDropped,
			severity: diag.SeverityError,
			detail:   "EOF",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newReplayTestServer(t, func(w http.ResponseWriter) {
				if test.status == connectionDropped {
					panic(http.ErrAbortHandler)
				}
				http.Error(w, test.body, test.status)
			})
			serverURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			client, err := sdk.NewClient(&sdk.Config{URL: serverURL, Organization: "my-org", DisableOkta: true})
			require.NoError(t, err)
			client.HTTP = server.Client() // The default client retries server errors for several seconds.
			slo := &SLOResource{client: &sdkClient{client: client}}
			model := getExampleSLOResource(t)
			plan := tfsdk.Plan{Schema: sloResourceSchema}
			require.False(t, plan.Set(t.Context(), model).HasError())
			model.RetrieveHistoricalDataFrom = types.StringValue(time.Now().Add(-time.Hour).Format(time.RFC3339))
			config := tfsdk.Plan{Schema: sloResourceSchema}
			require.False(t, config.Set(t.Context(), model).HasError())
			response := resource.CreateResponse{State: tfsdk.State{Schema: sloResourceSchema}}

			slo.Create(t.Context(), resource.CreateRequest{
				Plan:   plan,
				Config: tfsdk.Config{Schema: sloResourceSchema, Raw: config.Raw},
			}, &response)

			require.Len(t, response.Diagnostics, 1)
			assert.Equal(t, test.severity, response.Diagnostics[0].Severity())
			assert.Contains(t, response.Diagnostics[0].Detail(), test.detail)
			var created SLOResourceModel
			require.False(t, response.State.Get(t.Context(), &created).HasError())
			assert.Equal(t, model.Name, created.Name, "the created SLO stays in the state")
		})
	}
}

func TestAccSLOResource_refusedReplayDoesNotReplaceSLO(t *testing.T) {
	testAccSetup(t)
	unsetProviderConfigEnv(t)
	t.Setenv("TERRAFORM_NOBL9_DISABLE_OKTA", "true")
	var replayRequests atomic.Int32
	server := newReplayTestServer(t, func(w http.ResponseWriter) {
		replayRequests.Add(1)
		http.Error(w, "integration_does_not_support_replay", http.StatusBadRequest)
	})
	config := fmt.Sprintf(`
provider "nobl9" {
  organization   = "my-org"
  ingest_url     = %q
  no_config_file = true
}

resource "nobl9_slo" "this" {
  name                          = "slo"
  project                       = "default"
  service                       = "service"
  budgeting_method              = "Occurrences"
  retrieve_historical_data_from = %q

  indicator {
    name    = "prometheus"
    project = "default"
    kind    = "Agent"
  }

  objective {
    name         = "objective"
    display_name = "Objective"
    op           = "lt"
    target       = 0.9
    value        = 1
    raw_metric {
      query {
        prometheus {
          promql = "up"
        }
      }
    }
  }

  time_window {
    count      = 1
    is_rolling = true
    unit       = "Hour"
  }
}`, server.URL, time.Now().Add(-time.Hour).Format(time.RFC3339))

	expectAction := func(action plancheck.ResourceActionType) resourceTest.ConfigPlanChecks {
		return resourceTest.ConfigPlanChecks{
			PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("nobl9_slo.this", action)},
		}
	}
	resourceTest.Test(t, resourceTest.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"nobl9": func() (tfprotov6.ProviderServer, error) { return testAccNewMux(context.Background()) },
		},
		Steps: []resourceTest.TestStep{
			{Config: config, ConfigPlanChecks: expectAction(plancheck.ResourceActionCreate)},
			{Config: config, ConfigPlanChecks: expectAction(plancheck.ResourceActionNoop)},
		},
	})
	assert.EqualValues(t, 1, replayRequests.Load())
}

// newReplayTestServer returns an API that stores the applied object
// and answers Replay requests with respondToReplay.
func newReplayTestServer(t *testing.T, respondToReplay func(w http.ResponseWriter)) *httptest.Server {
	t.Helper()
	applied := []byte("[]")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/timetravel"):
			respondToReplay(w)
		case strings.HasSuffix(r.URL.Path, "/apply"):
			body, err := io.ReadAll(r.Body)
			if assert.NoError(t, err) && assert.True(t, json.Valid(body)) {
				applied = body
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(applied)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
