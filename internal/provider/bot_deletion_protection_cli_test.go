package provider

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6/tf6server"
)

// The testing framework has no -replace option, so these tests drive the
// Terraform CLI (from PATH, as the framework and CI do) directly. The provider
// is served from this test process and reattached, against the local fake
// API: no production resources are touched.

const botyardProviderAddr = "registry.terraform.io/botyard-ai/botyard"

// reattachConfig is one TF_REATTACH_PROVIDERS entry, the same shape
// terraform-plugin-go's managed-debug mode encodes (tf6server.Serve): go-plugin's
// ReattachConfig has a net.Addr, which does not encode as Terraform reads it.
type reattachConfig struct {
	Protocol        string
	ProtocolVersion int
	Pid             int
	Test            bool
	Addr            reattachConfigAddr
}

type reattachConfigAddr struct {
	Network string
	String  string
}

// terraformCLI runs one terraform command in dir against a fresh in-process
// provider server and returns its combined output.
func terraformCLI(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reattachCh := make(chan *plugin.ReattachConfig, 1)
	closeCh := make(chan struct{})
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- tf6server.Serve(botyardProviderAddr, providerserver.NewProtocol6(New("test")()),
			tf6server.WithDebug(ctx, reattachCh, closeCh), tf6server.WithoutLogStderrOverride())
	}()
	var cfg *plugin.ReattachConfig
	select {
	case cfg = <-reattachCh:
	case err := <-serveErr:
		t.Fatalf("serve provider: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("provider server did not start")
	}
	reattach, err := json.Marshal(map[string]reattachConfig{botyardProviderAddr: {
		Protocol:        string(cfg.Protocol),
		ProtocolVersion: cfg.ProtocolVersion,
		Pid:             cfg.Pid,
		Test:            cfg.Test,
		Addr:            reattachConfigAddr{Network: cfg.Addr.Network(), String: cfg.Addr.String()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("terraform", append(args, "-no-color")...) //nolint:gosec // G204: test-only, fixed binary, args are literals from the test table
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TF_REATTACH_PROVIDERS="+string(reattach), "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1")
	out, runErr := cmd.CombinedOutput()
	cancel()
	select {
	case <-closeCh:
	case <-time.After(30 * time.Second):
		t.Error("provider server did not stop")
	}
	return string(out), runErr
}

// -replace is replanned by core with a null prior state, like
// replace_triggered_by. A protected bot, and an unprotected one whose
// refreshed runtime is not classified, are both refused before any create.
func TestDeletionProtection_TerraformReplaceOptionRefused(t *testing.T) {
	cases := []struct {
		name string
		// config is the bot to create; unclassified makes the fake report a
		// harness the provider does not recognize before -replace.
		config       func(t *testing.T, endpoint string) string
		unclassified bool
		want         string
	}{
		{"protected", func(_ *testing.T, endpoint string) string { return nativeProtectionConfig(endpoint, "", "", "") }, false,
			"Terraform requested replacement of a bot that has deletion_protection enabled"},
		{"unprotected_unclassified", func(t *testing.T, endpoint string) string {
			return unclassifiedReplacementConfig(t, endpoint, "", "")
		}, true, "Bot runtime must be classified before deletion"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, srv := newFakeNativeBotAPI(t)
			dir := t.TempDir()
			cfg := tc.config(t, srv.URL)
			write := func(config string) {
				if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			run := func(args ...string) string {
				out, err := terraformCLI(t, dir, args...)
				if err != nil {
					t.Fatalf("terraform %s: %v\n%s", strings.Join(args, " "), err, out)
				}
				return out
			}
			refused := func(args ...string) {
				out, err := terraformCLI(t, dir, args...)
				if err == nil || !strings.Contains(strings.Join(strings.Fields(out), " "), tc.want) {
					t.Fatalf("terraform %s: want refusal %q, err=%v\n%s", strings.Join(args, " "), tc.want, err, out)
				}
			}
			write(cfg)
			run("init", "-input=false")
			run("apply", "-input=false", "-auto-approve")
			if tc.unclassified {
				setFake(api, func(a *fakeNativeBotAPI) { a.harness = unknownFakeHarness })
			}
			refused("plan", "-input=false", "-replace="+protectedNativeBot)
			refused("apply", "-input=false", "-auto-approve", "-replace="+protectedNativeBot)
			if creates, deletes := fakeBotCalls(api); creates != 1 || deletes != 0 {
				t.Fatalf("refused -replace: creates=%d (want 1) deletes=%d (want 0)", creates, deletes)
			}

			// Teardown: classified and unprotected, the bot is destroyed.
			setFake(api, func(a *fakeNativeBotAPI) { a.harness = "" })
			write(unprotectedBotConfig(strings.Replace(cfg, "  deletion_protection = false\n", "", 1)))
			run("apply", "-input=false", "-auto-approve")
			run("destroy", "-input=false", "-auto-approve")
			if exists, deletes := fakeBotCounts(api); exists || deletes != 1 {
				t.Fatalf("teardown: exists=%v deletes=%d", exists, deletes)
			}
		})
	}
}
