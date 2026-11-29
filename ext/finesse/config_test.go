package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestParseConfig_MissingAllowOrigin verifies that the server refuses to start
// without --allow-origin. ParseConfig calls log.Fatal, so we run it in a
// subprocess and assert a non-zero exit.
func TestParseConfig_MissingAllowOrigin(t *testing.T) {
	if os.Getenv("TEST_PARSE_CONFIG") == "1" {
		ParseConfig()
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestParseConfig_MissingAllowOrigin$")
	cmd.Env = append(os.Environ(),
		"TEST_PARSE_CONFIG=1",
		"FINESSE_SIGNING_KEY=deadbeef",
	)
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected ParseConfig to exit non-zero without --allow-origin")
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		if exitErr.ExitCode() == 0 {
			t.Fatal("expected non-zero exit code")
		}
	}
}

// TestParseConfig_MissingSigningKey verifies that the server refuses to start
// without FINESSE_SIGNING_KEY.
func TestParseConfig_MissingSigningKey(t *testing.T) {
	out, err := runParseConfig(t, nil, "--allow-origin", "http://localhost:3000")
	if err == nil || !strings.Contains(out, "FINESSE_SIGNING_KEY") {
		t.Fatalf("expected a FINESSE_SIGNING_KEY failure, got err=%v output:\n%s", err, out)
	}
}

// TestParseConfig_BadSigningKeysHex verifies that one bad entry in
// FINESSE_SIGNING_KEYS stops startup instead of silently dropping the key.
func TestParseConfig_BadSigningKeysHex(t *testing.T) {
	out, err := runParseConfig(t, []string{"FINESSE_SIGNING_KEYS=deadbeef,nothex"}, "--allow-origin", "http://localhost:3000")
	if err == nil || !strings.Contains(out, "valid hex") {
		t.Fatalf("expected an invalid hex failure, got err=%v output:\n%s", err, out)
	}
}

// TestParseConfig_DBURLPrecedence pins where the PostgreSQL DSN comes from:
// FINESSE_DB_URL unless --db-url or --db-path is given on the command line.
func TestParseConfig_DBURLPrecedence(t *testing.T) {
	const envURL = "postgres://env@db.internal/cable"
	const flagURL = "postgres://flag@db.internal/cable"
	cases := []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"env only", []string{"FINESSE_DB_URL=" + envURL}, nil, `db-url="` + envURL + `" db-path="storage/development_cable.sqlite3"`},
		{"flag beats env", []string{"FINESSE_DB_URL=" + envURL}, []string{"--db-url", flagURL}, `db-url="` + flagURL + `"`},
		{"db-path beats env", []string{"FINESSE_DB_URL=" + envURL}, []string{"--db-path", "cable.sqlite3"}, `db-url="" db-path="cable.sqlite3"`},
		{"flag without env", nil, []string{"--db-url", flagURL}, `db-url="` + flagURL + `"`},
		{"neither", nil, nil, `db-url="" db-path="storage/development_cable.sqlite3"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := append([]string{"FINESSE_SIGNING_KEY=deadbeef"}, c.env...)
			args := append([]string{"--allow-origin", "http://localhost:3000"}, c.args...)
			out, err := runParseConfig(t, env, args...)
			if err != nil || !strings.Contains(out, c.want) {
				t.Fatalf("want %s, got err=%v output:\n%s", c.want, err, out)
			}
		})
	}
}

// TestParseConfig_InvalidDBURLNotLogged verifies that a malformed DSN stops
// startup without echoing it. pgx's own errors for these two would show
// s3cretpw: its password redaction misses unbalanced quotes and spaces.
func TestParseConfig_InvalidDBURLNotLogged(t *testing.T) {
	for _, dsn := range []string{
		`host=db.internal password='it\'s s3cretpw`,
		"host=db.internal password=hunter2 s3cretpw",
	} {
		env := []string{"FINESSE_SIGNING_KEY=deadbeef", "FINESSE_DB_URL=" + dsn}
		out, err := runParseConfig(t, env, "--allow-origin", "http://localhost:3000")
		if err == nil || !strings.Contains(out, "invalid PostgreSQL connection string") {
			t.Fatalf("expected an invalid DSN failure for %q, got err=%v output:\n%s", dsn, err, out)
		}
		if strings.Contains(out, "s3cretpw") || strings.Contains(out, "hunter2") {
			t.Fatalf("password leaked into output:\n%s", out)
		}
	}
}

// TestValidateDBURL_KeepsFileErrors verifies that file errors, which name a
// path and no credentials, still reach the operator.
func TestValidateDBURL_KeepsFileErrors(t *testing.T) {
	err := validateDBURL("postgres://app:s3cretpw@db.internal/cable?sslmode=verify-full&sslrootcert=/nonexistent/ca.pem")
	if err == nil || !strings.Contains(err.Error(), "/nonexistent/ca.pem") || strings.Contains(err.Error(), "s3cretpw") {
		t.Fatalf("want the CA path without the password, got %v", err)
	}
	if err := validateDBURL("postgres://app:s3cretpw@db.internal/cable"); err != nil {
		t.Fatalf("valid URL rejected: %v", err)
	}
}

// runParseConfig runs ParseConfig in a subprocess (it exits via log.Fatal on
// bad input) with only PATH, env, and args, returning its combined output.
func runParseConfig(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestParseConfigChild$", "--"}, args...)...)
	cmd.Env = append([]string{"TEST_PARSE_CONFIG_CHILD=1", "PATH=" + os.Getenv("PATH")}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestParseConfigChild is the subprocess side of runParseConfig.
func TestParseConfigChild(t *testing.T) {
	if os.Getenv("TEST_PARSE_CONFIG_CHILD") != "1" {
		t.Skip("subprocess helper for runParseConfig")
	}
	// The test binary's own flag parsing stopped at "--"; ParseConfig gets the rest.
	os.Args = append([]string{os.Args[0]}, flag.Args()...)
	cfg := ParseConfig()
	fmt.Printf("db-url=%q db-path=%q\n", cfg.DBURL, cfg.DBPath)
}

func TestParseSigningKeys_UnionOfBothVariables(t *testing.T) {
	keys, err := parseSigningKeys("aa", "bb, cc,")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 || keys[0][0] != 0xaa || keys[1][0] != 0xbb || keys[2][0] != 0xcc {
		t.Fatalf("keys = %x", keys)
	}
	if _, err := parseSigningKeys("", " , "); err == nil {
		t.Fatal("expected an error when no key is given")
	}
}
