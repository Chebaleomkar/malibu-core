package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
)

func TestResolveRemoveRetired(t *testing.T) {
	env := func(remove, retire string) map[string]string {
		return map[string]string{
			envReplicationRole: roleStandby, envPeerKeySeed: testSeed, envPeerURL: "https://peer.example:9444",
			envRetireDatabases: retire, envRemoveRetired: remove,
		}
	}
	for _, tc := range []struct {
		remove, retire string
		want, ok       bool
	}{
		{"", "", false, true},
		{"", "seller", false, true},
		{"seller", "seller", true, true},
		{" seller ", "analytics,seller", true, true},
		{"seller", "", false, false},
		{"seller", "analytics", false, false},
		{"gateway", "seller", false, false},
		{"seller,gateway", "seller", false, false},
		{"analytics", "analytics", false, false},
		{"true", "seller", false, false},
	} {
		o, err := resolveReplicationOptions(envOf(env(tc.remove, tc.retire)))
		if (err == nil) != tc.ok || o.RemoveRetiredSeller != tc.want {
			t.Errorf("remove=%q retire=%q: got %v, %v", tc.remove, tc.retire, o.RemoveRetiredSeller, err)
		}
	}
	if _, err := resolveReplicationOptions(envOf(map[string]string{envRemoveRetired: "seller"})); err == nil {
		t.Error("accepted without a replication role")
	}
}

func TestCheckRetiredSellerPath(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "gateway.db")
	if err := os.WriteFile(main, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link, hard := filepath.Join(dir, "soft.db"), filepath.Join(dir, "hard.db")
	if err := os.Symlink(main, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(main, hard); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "seller-market.db", main, dir + "/./gateway.db", main + "-wal", filepath.Join(dir, "gateway"), link, hard} {
		if err := checkRetiredSellerPath(bad, []string{main}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := checkRetiredSellerPath(filepath.Join(dir, "seller-market.db"), []string{main}); err != nil {
		t.Error(err)
	}
}

// writeSellerFiles leaves a retired seller database with every side file, and
// neighbours that must stay.
func writeSellerFiles(t *testing.T, dir string) (seller, others []string) {
	t.Helper()
	for _, suffix := range []string{
		"", "-wal", "-shm", "-journal", replica.MarkerSuffix, replica.MarkerSuffix + ".lock", replica.MarkerSuffix + ".tmp-1",
		replica.IdentitySuffix, replica.UnverifiedSuffix, replica.PairOwnerSuffix,
	} {
		seller = append(seller, "seller-market.db"+suffix)
	}
	others = []string{"other.db", "my-seller-market.db", "gateway.db.keep"}
	for _, name := range append(slices.Clone(seller), others...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return seller, others
}

func TestRemoveRetiredSeller(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seller-market.db")
	seller, others := writeSellerFiles(t, dir)
	slices.Sort(seller)
	if got := *retiredSellerFiles(path); !slices.Equal(got, seller) {
		t.Fatalf("listed %v, want %v", got, seller)
	}
	removeRetiredSeller(path)
	removeRetiredSeller(path) // nothing left: no error
	if got := retiredSellerFiles(path); got == nil || *got == nil || len(*got) != 0 {
		t.Fatalf("left %v", got)
	}
	for _, name := range others {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Error(err)
		}
	}

	// What cannot be removed or read stays listed, and does not stop the start.
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	removeRetiredSeller(path)
	if got := *retiredSellerFiles(path); !slices.Equal(got, []string{"seller-market.db"}) {
		t.Errorf("listed %v", got)
	}
	if got := *retiredSellerFiles(filepath.Join(dir, "missing", "seller-market.db")); !slices.Equal(got, []string{"seller-market.db"}) {
		t.Errorf("unreadable directory: listed %v", got)
	}
	if retiredSellerFiles("") != nil {
		t.Error("listed files without a path")
	}
}

func TestHeldStatusListsRetiredSellerFiles(t *testing.T) {
	url, stop := startTestPeer(t, func() replica.PeerStatus { return replica.PeerStatus{Role: replica.PeerRoleStandby} })
	defer stop()
	p, _ := newTestPrimaryStart(t, url)
	if _, body := heldCall(t, p, http.MethodGet, "/admin/replication/status", "read", ""); body["role"] != "held" || body["retired_seller_files"] != nil {
		t.Fatalf("without a path: %v", body)
	}
	p.repl.RetiredSellerPath = filepath.Join(filepath.Dir(p.mainPath()), "seller-market.db")
	if _, body := heldCall(t, p, http.MethodGet, "/admin/replication/status", "read", ""); body["retired_seller_files"] == nil {
		t.Fatalf("with a path: %v", body)
	}
}

// TestStartRemovesRetiredSeller runs the real main in a helper process, on both
// roles: with the setting the files are gone once the status answers, without it
// they stay and are listed, and -check removes nothing.
func TestStartRemovesRetiredSeller(t *testing.T) {
	if cfg := os.Getenv("GATEWAY_RETIRED_HELPER"); cfg != "" {
		os.Args = append([]string{"gateway", "-config", cfg}, strings.Fields(os.Getenv("GATEWAY_RETIRED_ARGS"))...)
		main()
		os.Exit(0)
	}
	const key = "test-operator-key-1234"
	start := func(t *testing.T, role, remove, args string, enabled bool) (dir, addr string, cmd *exec.Cmd) {
		t.Helper()
		dir, addr = t.TempDir(), freePort(t)
		cfg := filepath.Join(t.TempDir(), "gateway.yaml")
		body := strings.Join([]string{
			"storage:", "  driver: sqlite", "  db_path: " + filepath.Join(dir, "gateway.db"),
			"coordinator:", "  operator_key: " + key, "  service_token: test-service-token-5678",
			"auth:", "  key_hash_secret: test-key-hash-secret-9999", "  github_oauth_enabled: false",
			"  google_oauth_enabled: false", "  demo:", "    signing_secret: test-demo-signing-secret-0000",
			"seller_marketplace:", "  enabled: " + map[bool]string{true: "true", false: "false"}[enabled], "",
		}, "\n")
		if args == "overlap" {
			body, args = body+"  db_path: "+filepath.Join(dir, "gateway.db")+"\n", ""
		}
		if enabled {
			body += "  allow_shared_egress: true\n  db_path: " + filepath.Join(dir, "seller-market.db") + "\n"
		}
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{
			"GATEWAY_RETIRED_HELPER": cfg, "GATEWAY_RETIRED_ARGS": args,
			envReplicationRole: role, envPeerKeySeed: testSeed, envRetireDatabases: "seller", envRemoveRetired: remove,
		}
		if role != rolePrimary {
			env[envPeerURL], env[envStandbyListen] = "https://"+freePort(t), addr
		}
		if role != roleStandby {
			env[envPeerListen] = freePort(t)
			if args == "" {
				env["GATEWAY_RETIRED_ARGS"] = "-listen " + addr
			}
		}
		// A start that should have been refused would otherwise serve for good.
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		t.Cleanup(cancel)
		cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStartRemovesRetiredSeller$")
		cmd.Env = os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		return dir, addr, cmd
	}
	left := func(t *testing.T, dir string) []string {
		return *retiredSellerFiles(filepath.Join(dir, "seller-market.db"))
	}

	for _, role := range []string{roleStandby, rolePrimary, roleAuto} {
		for _, remove := range []string{"seller", ""} {
			t.Run(role+"/"+remove, func(t *testing.T) {
				t.Parallel()
				dir, addr, cmd := start(t, role, remove, "", false)
				seller, others := writeSellerFiles(t, dir)
				var log strings.Builder
				cmd.Stdout, cmd.Stderr = &log, &log
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				stopped := false
				stop := func() {
					if !stopped {
						stopped = true
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				}
				defer stop()
				var status struct {
					Role  string    `json:"role"`
					Files *[]string `json:"retired_seller_files"`
				}
				for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
					req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/admin/replication/status", nil)
					req.Header.Set("Authorization", "Bearer "+key)
					resp, err := http.DefaultClient.Do(req)
					if err == nil {
						err = json.NewDecoder(resp.Body).Decode(&status)
						_ = resp.Body.Close()
						if err == nil && resp.StatusCode == http.StatusOK {
							break
						}
					}
					if time.Now().After(deadline) {
						stop()
						t.Fatalf("no status: %v\n%s", err, log.String())
					}
				}
				want := role
				if role == roleAuto {
					want = roleStandby // nothing on disk to be the primary of
				}
				if status.Role != want || status.Files == nil {
					t.Fatalf("status %+v", status)
				}
				// Without the setting, a primary may still open the database to clean it.
				disk, kept := left(t, dir), remove == ""
				if slices.Contains(*status.Files, seller[0]) != kept || slices.Contains(disk, seller[0]) != kept || !kept && len(disk) != 0 {
					t.Fatalf("status %v, on disk %v", *status.Files, disk)
				}
				for _, name := range others {
					if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	t.Run("check", func(t *testing.T) {
		t.Parallel()
		dir, _, cmd := start(t, rolePrimary, "seller", "-check", false)
		seller, _ := writeSellerFiles(t, dir)
		if out, err := cmd.CombinedOutput(); err != nil || len(left(t, dir)) != len(seller) {
			t.Fatalf("%v, left %v\n%s", err, left(t, dir), out)
		}
	})
	t.Run("path of the gateway database", func(t *testing.T) {
		t.Parallel()
		dir, _, cmd := start(t, rolePrimary, "seller", "overlap", false)
		db := filepath.Join(dir, "gateway.db")
		if err := os.WriteFile(db, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := cmd.CombinedOutput()
		if data, readErr := os.ReadFile(db); err == nil || !strings.Contains(string(out), "overlaps") || readErr != nil || string(data) != "x" {
			t.Fatalf("%v, database %q %v\n%s", err, data, readErr, out)
		}
	})
	t.Run("marketplace on", func(t *testing.T) {
		t.Parallel()
		dir, _, cmd := start(t, rolePrimary, "seller", "", true)
		seller, _ := writeSellerFiles(t, dir)
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "invalid replication options") || len(left(t, dir)) != len(seller) {
			t.Fatalf("%v, left %v\n%s", err, left(t, dir), out)
		}
	})
}
