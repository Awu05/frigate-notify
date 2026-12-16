package apiv1

import (
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2/humatest"
)

func TestPostReload(t *testing.T) {
	// The reload handler re-loads config.yml in a background goroutine and calls
	// log.Fatal when the config is invalid, which exits the whole test binary when
	// no real config / Frigate server is available.
	t.Skip("reload triggers a real config load that exits the process without a valid config.yml")

	_, api := humatest.New(t)

	Registerv1Routes(api)

	resp := api.Post("/api/v1/reload")

	if resp.Code != http.StatusAccepted {
		t.Error("Expected HTTP 202, got ", resp.Code)
	}
}
