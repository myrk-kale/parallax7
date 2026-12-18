package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"

	"github.com/myrk-kale/parallax7/internal/extension"
)

const (
	cursorRun    = "/agent.v1.AgentService/Run"
	connectProto = "application/connect+proto"
)

// ValidateCursorPlan ensures every participant on Run can veto a message and
// none can synthesize a successful reply or rewrite it after inspection.
func ValidateCursorPlan(plan *extension.Plan) error {
	parts := plan.Select("cursor", http.MethodPost, cursorRun)
	if len(parts) == 0 {
		return errors.New("--inspect-cursor requires a Wasm policy matching POST /agent.v1.AgentService/Run on route cursor")
	}
	for _, p := range parts {
		if !p.Required || !p.Hooks[extension.OnMessage] || !p.Framings[extension.Connect] ||
			!p.Permissions[extension.ResponseMessagesRead] || len(p.Permissions) != 1 {
			return fmt.Errorf("cursor extension %q must be required and inspect connect responses with onMessage and response.messages.read only", p.ID)
		}
	}
	return nil
}

// Only the unary setup methods used by the standalone CLI bypass model hooks.
// In particular, never pass RunSSE, RunPoll or a new streaming RPC through here.
func cursorSetup(path string) bool {
	switch path {
	case "/auth/exchange_user_api_key",
		"/aiserver.v1.AnalyticsService/BootstrapStatsig",
		"/aiserver.v1.AiService/AvailableModels",
		"/aiserver.v1.AiService/GetDefaultModelForCli",
		"/aiserver.v1.AiService/GetUsableModels",
		"/aiserver.v1.ServerConfigService/GetServerConfig",
		"/aiserver.v1.DashboardService/GetCliDownloadUrl",
		"/aiserver.v1.DashboardService/GetDeploymentIntegrationAvailability",
		"/aiserver.v1.DashboardService/GetEffectiveUserPlugins",
		"/aiserver.v1.DashboardService/GetGlobalCommands",
		"/aiserver.v1.DashboardService/GetManagedSkills",
		"/aiserver.v1.DashboardService/GetMe",
		"/aiserver.v1.DashboardService/GetTeamAdminSettingsOrEmptyIfNotInTeam",
		"/aiserver.v1.DashboardService/GetTeamReposOrEmptyIfNotInTeam",
		"/aiserver.v1.DashboardService/GetUserPrivacyMode",
		"/aiserver.v1.DashboardService/ListMarketplaces":
		return true
	}
	return false
}

func cursorEndpoint(plan *extension.Plan, run http.Handler, setup *httputil.ReverseProxy) http.Handler {
	invalid := ValidateCursorPlan(plan)
	setup.ModifyResponse = func(res *http.Response) error {
		if res.StatusCode == 101 || res.StatusCode/100 == 3 {
			return errors.New("unexpected Cursor setup redirect or upgrade")
		}
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		types := r.Header.Values("Content-Type")
		switch {
		case invalid != nil:
			writeLocalError(w, "cursor", 503, invalid.Error())
		case r.Method != http.MethodPost || r.Header.Get("Upgrade") != "" || len(types) != 1:
			writeLocalError(w, "cursor", 400, "unsupported Cursor request")
		case path == cursorRun:
			if r.ProtoMajor != 2 || types[0] != connectProto {
				writeLocalError(w, "cursor", 415, "Cursor Run requires HTTP/2 and application/connect+proto")
				return
			}
			// Response compression is negotiated independently from the request.
			r.Header.Del("Connect-Accept-Encoding")
			run.ServeHTTP(w, r)
		case cursorSetup(path) && (types[0] == "application/json" || types[0] == "application/proto"):
			setup.ServeHTTP(w, r)
		default:
			writeLocalError(w, "cursor", 403, "unsupported Cursor RPC")
		}
	})
}

func checkCursorResponse(res *http.Response) error {
	types := res.Header.Values("Content-Type")
	if res.StatusCode != http.StatusOK || len(types) != 1 || types[0] != connectProto {
		return errors.New("expected a Cursor Connect stream")
	}
	for _, h := range []string{"Content-Encoding", "Connect-Content-Encoding"} {
		for _, v := range res.Header.Values(h) {
			if !identity(v) {
				return errors.New("unsupported Cursor compression")
			}
		}
	}
	return nil
}
