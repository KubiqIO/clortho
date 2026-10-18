//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

// These tests exercise only the published HTTP API. The production image runs
// its own configuration loading, migrations, middleware, and database stores.
type instance struct {
	app        testcontainers.Container
	db         *postgres.PostgresContainer
	network    *testcontainers.DockerNetwork
	image      string
	baseURL    string
	client     *http.Client
	secret     string
	auth       string
	publicKey  ed25519.PublicKey
	privateKey ed25519.PrivateKey
}

func startInstance(t *testing.T) *instance {
	t.Helper()
	ctx := context.Background()
	nw, err := network.New(ctx)
	require.NoError(t, err)
	testcontainers.CleanupNetwork(t, nw)

	db, err := postgres.Run(ctx, "postgres:15-alpine",
		postgres.WithDatabase("clortho_e2e"),
		postgres.WithUsername("clortho"),
		postgres.WithPassword("e2e-password"),
		network.WithNetwork([]string{"db"}, nw),
		// PostgreSQL briefly starts a temporary server while initializing a
		// fresh database. Wait for the final server before starting Clortho.
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(90*time.Second), wait.ForListeningPort("5432/tcp")),
	)
	if db != nil {
		collectAndCleanup(t, "postgres", db)
	}
	require.NoError(t, err)

	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	f := &instance{
		db: db, network: nw, secret: uuid.NewString(),
		publicKey: publicKey, privateKey: privateKey,
		client: &http.Client{Timeout: 10 * time.Second},
	}
	f.auth = adminToken(t, f.secret, time.Now().Add(time.Hour))
	f.startApp(t, false)
	return f
}

func (f *instance) startApp(t *testing.T, rateLimited bool) {
	t.Helper()
	// Trust forwarded addresses only in this isolated test network, so IP
	// policies can be exercised without depending on the Docker host's IP.
	configuration := fmt.Sprintf(`trusted_proxies: ["0.0.0.0/0", "::/0"]
rate_limit_admin:
  enabled: %t
  requests_per_second: 0.0001
  burst: 2
rate_limit_check:
  enabled: %t
  requests_per_second: 0.0001
  burst: 2
`, rateLimited, rateLimited)
	req := testcontainers.ContainerRequest{
		Image:        f.image,
		ExposedPorts: []string{"8080/tcp"},
		Networks:     []string{f.network.Name},
		Env: map[string]string{
			"DATABASE_URL":                 "postgres://clortho:e2e-password@db:5432/clortho_e2e?sslmode=disable",
			"PORT":                         "8080",
			"ADMIN_SECRET":                 f.secret,
			"RESPONSE_SIGNING_PRIVATE_KEY": base64.StdEncoding.EncodeToString(f.privateKey),
			"RESPONSE_SIGNING_PUBLIC_KEY":  base64.StdEncoding.EncodeToString(f.publicKey),
		},
		Files: []testcontainers.ContainerFile{{
			Reader: strings.NewReader(configuration), ContainerFilePath: "/app/config.yaml", FileMode: 0o644,
		}},
		WaitingFor: wait.ForHTTP("/health").WithPort("8080/tcp").WithStartupTimeout(90 * time.Second),
	}
	if f.image == "" {
		var buildLog bytes.Buffer
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("Docker build output:\n%s", buildLog.String())
			}
		})
		req.FromDockerfile = testcontainers.FromDockerfile{
			Context: "../..", Dockerfile: "Dockerfile", BuildLogWriter: &buildLog,
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	app, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req, Started: true,
	})
	collectAndCleanup(t, "clortho", app)
	require.NoError(t, err, "build and start the production Dockerfile")
	f.app = app
	inspection, err := app.Inspect(ctx)
	require.NoError(t, err)
	f.image = inspection.Config.Image
	f.refreshURL(t)
}

func collectAndCleanup(t *testing.T, name string, container testcontainers.Container) {
	t.Helper()
	if container == nil {
		return
	}
	testcontainers.CleanupContainer(t, container)
	// Registered after termination so diagnostics are collected first, even
	// when startup or a subtest fails. CI also preserves them as an artifact.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		reader, err := container.Logs(ctx)
		if err != nil {
			t.Logf("read %s logs: %v", name, err)
			return
		}
		defer reader.Close()
		logs, err := io.ReadAll(reader)
		if err != nil {
			t.Logf("read %s logs: %v", name, err)
		}
		t.Logf("%s container logs:\n%s", name, logs)
		if directory := os.Getenv("E2E_ARTIFACT_DIR"); directory != "" {
			err := os.MkdirAll(directory, 0o755)
			if err == nil {
				filename := strings.ReplaceAll(t.Name(), "/", "-") + "-" + name + ".log"
				err = os.WriteFile(filepath.Join(directory, filename), logs, 0o644)
			}
			if err != nil {
				t.Logf("save %s logs: %v", name, err)
			}
		}
	})
}

func (f *instance) refreshURL(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	host, err := f.app.Host(ctx)
	require.NoError(t, err)
	port, err := f.app.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	f.baseURL = "http://" + net.JoinHostPort(host, port.Port())
}

func adminToken(t *testing.T, secret string, expiry time.Time) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "e2e-admin", "exp": expiry.Unix(),
	}).SignedString([]byte(secret))
	require.NoError(t, err)
	return "Bearer " + token
}

func (f *instance) call(t *testing.T, method, path string, body any, status int, headers ...map[string]string) []byte {
	t.Helper()
	var encoded []byte
	if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req, err := http.NewRequest(method, f.baseURL+path, bytes.NewReader(encoded))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "clortho-e2e")
	req.Header.Set("X-Forwarded-For", "198.51.100.10")
	if strings.HasPrefix(path, "/admin/") {
		req.Header.Set("Authorization", f.auth)
	}
	for _, overrides := range headers {
		for name, value := range overrides {
			req.Header.Set(name, value)
		}
	}
	resp, err := f.client.Do(req)
	require.NoError(t, err, "%s %s", method, path)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, "%s %s: %s", method, path, data)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")
	// Verify the actual headers received over the network, including on
	// authentication, validation and rate-limit errors.
	timestamp := resp.Header.Get("X-Clortho-Timestamp")
	stamp, err := time.Parse(time.RFC3339, timestamp)
	require.NoError(t, err, "response timestamp for %s %s", method, path)
	require.WithinDuration(t, time.Now(), stamp, 30*time.Second)
	signature, err := base64.StdEncoding.DecodeString(resp.Header.Get("X-Clortho-Signature"))
	require.NoError(t, err)
	require.True(t, ed25519.Verify(f.publicKey, append([]byte(timestamp+"."), data...), signature),
		"invalid response signature for %s %s", method, path)
	if status == http.StatusServiceUnavailable {
		require.Equal(t, "30", resp.Header.Get("Retry-After"))
	}
	return data
}

func decode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var result T
	require.NoError(t, json.Unmarshal(data, &result), "%s", data)
	return result
}

func licenseHeader(key string) map[string]string {
	return map[string]string{"X-License-Key": key}
}
