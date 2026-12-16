//go:build browser_e2e && !dev

package main

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestBrowserPasskeyAccountLifecycle(t *testing.T) {
	t.Setenv("FEEDLR_VITE_URL", "")
	srv := httptest.NewUnstartedServer(nil)
	defer srv.Close()
	host := fmt.Sprintf("localhost:%d", srv.Listener.Addr().(*net.TCPAddr).Port)
	srv.Config.Handler = productionApp(t, host)
	srv.Start()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "node", "web/scripts/auth-browser.mjs")
	command.Env = append(os.Environ(), "FEEDLR_E2E_ORIGIN=http://"+host, "FEEDLR_E2E_OUTPUT="+t.TempDir())
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("real browser passkey lifecycle failed: %v\n%s", err, output)
	}
	t.Logf("%s", output)
}
