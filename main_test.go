package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"io"
	"log"
	"log/slog"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	t10obs "NyanQL/tools/sqlserver-t10/observer"
	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/gorilla/websocket"
	"github.com/mattn/go-sqlite3"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"
	"golang.org/x/crypto/argon2"
)

func captureServiceLogs(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	writer, flags, prefix, previousLevel := log.Writer(), log.Flags(), log.Prefix(), serviceLogLevel.Level()
	var output bytes.Buffer
	log.SetOutput(&output)
	log.SetFlags(0)
	log.SetPrefix("")
	serviceLogLevel.Set(level)
	t.Cleanup(func() {
		log.SetOutput(writer)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
		serviceLogLevel.Set(previousLevel)
	})
	return &output
}

func TestServiceLoggingLevelsAndErrorPrivacy(t *testing.T) {
	output := captureServiceLogs(t, slog.LevelInfo)
	secretError := errors.New("password=private-error\nforged log line")
	serviceLog(slog.LevelDebug, "hidden_debug_event")
	logServiceError(slog.LevelError, "execution_failed", secretError, "api", "example\napi")
	if strings.Contains(output.String(), "private-error") || strings.Contains(output.String(), "hidden_debug_event") {
		t.Fatalf("info log contains debug data: %s", output.String())
	}
	if bytes.Count(output.Bytes(), []byte("\n")) != 1 {
		t.Fatalf("log injection produced extra lines: %s", output.String())
	}
	record := decodeTestJSONObject(t, output.Bytes())
	if record["msg"] != "execution_failed" || record["level"] != "ERROR" || record["error_type"] == nil || record["api"] != "example\napi" {
		t.Fatalf("missing diagnostic metadata: %#v", record)
	}
	output.Reset()
	serviceLogLevel.Set(slog.LevelDebug)
	logServiceError(slog.LevelError, "execution_failed", secretError)
	record = decodeTestJSONObject(t, output.Bytes())
	if record["error_detail"] != secretError.Error() {
		t.Fatalf("debug log missing error detail: %#v", record)
	}
	output.Reset()
	serviceLogLevel.Set(slog.LevelError)
	serviceLog(slog.LevelInfo, "hidden_info")
	serviceLog(slog.LevelWarn, "hidden_warning")
	if output.Len() != 0 {
		t.Fatalf("error level emitted lower levels: %s", output.String())
	}
}

func TestSetupLoggerRejectsInvalidLevelWithoutChangingOutput(t *testing.T) {
	output := captureServiceLogs(t, slog.LevelInfo)
	previous := config.Log
	t.Cleanup(func() { config.Log = previous })
	config.Log = LogConfig{Level: "verbose"}
	if err := setupLogger(t.TempDir()); err == nil {
		t.Fatal("invalid log.Level was accepted")
	}
	if log.Writer() != output || serviceLogLevel.Level() != slog.LevelInfo {
		t.Fatal("invalid configuration partially changed the logger")
	}
}

func TestRuntimeLoggingDoesNotDumpPayloads(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	output := captureServiceLogs(t, slog.LevelDebug)
	// Catch direct stdout writes as well as writes through the logger.
	stdoutFile, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = stdoutFile
	t.Cleanup(func() { os.Stdout = oldStdout; stdoutFile.Close() })
	sqlFile := filepath.Join(t.TempDir(), "query.sql")
	writeTestFile(t, sqlFile, "SELECT 'private-sql-source' AS value;")
	check := writeTestScript(t, `const secret = "private-check-source"; ({success:true,status:200})`)
	push := writeTestScript(t, `({value:"private-push-result"})`)
	script := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q, {}); ({ok:true})`, sqlFile))
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"query": {SQL: []string{sqlFile}, ParamCheck: check, Push: "push"},
		"push":  {Script: push, Runtime: APIRuntimeConfig{Settings: map[string]interface{}{"secret": "private-config-value"}}},
		"js":    {Script: script},
	}, "", [32]byte{})
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })
	for _, api := range []string{"query", "js"} {
		response := httptest.NewRecorder()
		handleRequestWithSnapshot(snapshot, response, httptest.NewRequest("GET", "/"+api, nil))
		if response.Code != 200 {
			t.Fatalf("%s failed: %s", api, response.Body.String())
		}
	}
	rpc := httptest.NewRecorder()
	handleJSONRPCWithSnapshot(snapshot, rpc, httptest.NewRequest("POST", "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"push"}`)))
	if rpc.Code != 200 || !strings.Contains(rpc.Body.String(), "private-push-result") {
		t.Fatalf("JSON-RPC execution changed: %s", rpc.Body.String())
	}
	for _, secret := range []string{"private-sql-source", "private-check-source", "private-push-result", "private-config-value"} {
		if strings.Contains(output.String(), secret) {
			t.Fatalf("automatic log exposed %s: %s", secret, output.String())
		}
	}
	stdout, err := os.ReadFile(stdoutFile.Name())
	if err != nil || len(stdout) != 0 {
		t.Fatalf("runtime wrote directly to stdout: %q (error=%v)", stdout, err)
	}
	if !strings.Contains(output.String(), "push_broadcast") {
		t.Fatalf("missing push metadata: %s", output.String())
	}
}

func TestScriptConsoleLoggingRequiresDebug(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	output := captureServiceLogs(t, slog.LevelInfo)
	script := writeTestScript(t, `console.log("private-console-message\nsecond line"); ({ok:true})`)
	if _, err := runScript([]string{script}, nil); err != nil {
		t.Fatal(err)
	}
	if output.Len() != 0 {
		t.Fatalf("info log exposed console: %s", output.String())
	}
	serviceLogLevel.Set(slog.LevelDebug)
	if _, err := runScript([]string{script}, nil); err != nil {
		t.Fatal(err)
	}
	record := decodeTestJSONObject(t, output.Bytes())
	if record["message"] != "private-console-message\nsecond line" {
		t.Fatalf("debug console changed message: %#v", record)
	}
	output.Reset()
	if _, err := runScriptWithRuntimeWithSnapshot(currentAPISnapshot(), []string{script}, nil, APIRuntimeConfig{}, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "private-console-message") {
		t.Fatalf("restricted runtime exposed console: %s", output.String())
	}
	if len(boundedLogText(strings.Repeat("x", 10000))) > 4200 {
		t.Fatal("debug text was not bounded")
	}
}

func TestWebSocketLoggingPrivacyAndNormalClose(t *testing.T) {
	output := captureServiceLogs(t, slog.LevelInfo)
	endpoint := "wss://user:private-password@example.com/private-path?token=private-token#private-fragment"
	serviceLog(slog.LevelInfo, "ws_client_starting", "origin", logURLOrigin(endpoint))
	record := decodeTestJSONObject(t, output.Bytes())
	if record["origin"] != "wss://example.com" {
		t.Fatalf("URL was not sanitized: %#v", record)
	}
	output.Reset()
	logWebSocketDisconnect("ws_client_disconnected", "example", fmt.Errorf("read: %w", &websocket.CloseError{Code: 1000, Text: "private-close-text"}))
	if output.Len() != 0 {
		t.Fatalf("normal close logged as a warning: %s", output.String())
	}
	logWebSocketDisconnect("ws_client_disconnected", "example", &websocket.CloseError{Code: 1006, Text: "private-close-text"})
	record = decodeTestJSONObject(t, output.Bytes())
	if record["level"] != "WARN" || record["close_code"] != float64(1006) || strings.Contains(output.String(), "private-close-text") {
		t.Fatalf("unexpected disconnect log: %#v", record)
	}
}

func TestMCPStdioProcessLogging(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "tool.js"), `console.log("stdio-console-marker"); ({ok:true})`)
	writeTestFile(t, filepath.Join(dir, "api.json"), `{"tool":{"script":"tool.js"},"mcp":{"type":"mcp","transport":"stdio","tools":["tool"]}}`)
	input := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\"}}\n" +
		"{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n" +
		"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"tool\",\"arguments\":{}}}\n"
	for _, tc := range []struct {
		name, level string
		file        bool
	}{
		{name: "default_stderr"},
		{name: "debug_stderr", level: "debug"},
		{name: "rotating_file", file: true},
		{name: "debug_rotating_file", level: "debug", file: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logFile := filepath.Join(dir, tc.name+".log")
			cfg, err := json.Marshal(Config{DatabaseType: "sqlite", DBName: filepath.Join(dir, tc.name+".db"), Log: LogConfig{EnableLogging: tc.file, Filename: logFile, Level: tc.level}})
			if err != nil {
				t.Fatal(err)
			}
			configFile := filepath.Join(dir, tc.name+".json")
			writeTestFile(t, configFile, string(cfg))
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMCPStdioLoggingHelper$", "--", "--config", configFile, "--api", filepath.Join(dir, "api.json"), "--mcp-server", "mcp")
			cmd.Env = append(os.Environ(), "NYANQL_TEST_STDIO_LOGGING_CHILD=1")
			cmd.Stdin = strings.NewReader(input)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("stdio process failed: %v; stderr=%s", err, stderr.String())
			}
			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			if len(lines) != 2 {
				t.Fatalf("stdout contains non-protocol data: %s", stdout.String())
			}
			for _, line := range lines {
				record := decodeTestJSONObject(t, []byte(line))
				if record["jsonrpc"] != "2.0" || record["error"] != nil {
					t.Fatalf("invalid protocol response: %s", line)
				}
			}
			logs := stderr.Bytes()
			if tc.file {
				if len(logs) != 0 {
					t.Fatalf("file logging also wrote stderr: %s", logs)
				}
				logs, err = os.ReadFile(logFile)
				if err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Contains(logs, []byte("mcp_stdio_starting")) {
				t.Fatalf("missing startup diagnostics: %s", logs)
			}
			for _, line := range bytes.Split(bytes.TrimSpace(logs), []byte("\n")) {
				decodeTestJSONObject(t, line)
			}
			if bytes.Contains(logs, []byte("stdio-console-marker")) != (tc.level == "debug") {
				t.Fatalf("unexpected console logging: %s", logs)
			}
		})
	}
}

func TestMCPStdioLoggingHelper(t *testing.T) {
	if os.Getenv("NYANQL_TEST_STDIO_LOGGING_CHILD") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			main()
			os.Exit(0) // Do not let the test runner write PASS to protocol stdout.
		}
	}
	os.Exit(2)
}

func TestGetParamCheckScriptPath(t *testing.T) {
	tests := []struct {
		name     string
		config   APIConfig
		wantPath string
	}{
		{
			name:     "uses check as alias",
			config:   APIConfig{Check: "./javascript/check.js"},
			wantPath: "./javascript/check.js",
		},
		{
			name:     "uses paramCheck",
			config:   APIConfig{ParamCheck: "./javascript/param_check.js"},
			wantPath: "./javascript/param_check.js",
		},
		{
			name:     "paramCheck takes precedence",
			config:   APIConfig{Check: "./javascript/check.js", ParamCheck: "./javascript/param_check.js"},
			wantPath: "./javascript/param_check.js",
		},
		{
			name:     "empty when no check configured",
			config:   APIConfig{},
			wantPath: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getParamCheckScriptPath(tt.config); got != tt.wantPath {
				t.Fatalf("getParamCheckScriptPath() = %q, want %q", got, tt.wantPath)
			}
		})
	}
}

func TestAPIConfigUnmarshalCheckAlias(t *testing.T) {
	var config APIConfig
	if err := json.Unmarshal([]byte(`{"check":"./javascript/check.js"}`), &config); err != nil {
		t.Fatalf("json.Unmarshal() failed: %v", err)
	}
	if config.ParamCheck != "./javascript/check.js" {
		t.Fatalf("ParamCheck = %q, want %q", config.ParamCheck, "./javascript/check.js")
	}
	if config.Check != "" {
		t.Fatalf("Check = %q, want empty deprecated alias field", config.Check)
	}
}

func TestAPIConfigUnmarshalParamCheckPrecedence(t *testing.T) {
	var config APIConfig
	data := []byte(`{"check":"./javascript/check.js","paramCheck":"./javascript/param_check.js"}`)
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatalf("json.Unmarshal() failed: %v", err)
	}
	if config.ParamCheck != "./javascript/param_check.js" {
		t.Fatalf("ParamCheck = %q, want %q", config.ParamCheck, "./javascript/param_check.js")
	}
}

func TestAPIConfigUnmarshalOutCheck(t *testing.T) {
	var config APIConfig
	if err := json.Unmarshal([]byte(`{"outCheck":"./javascript/out_check.js"}`), &config); err != nil {
		t.Fatalf("json.Unmarshal() failed: %v", err)
	}
	if config.OutCheck != "./javascript/out_check.js" {
		t.Fatalf("OutCheck = %q, want %q", config.OutCheck, "./javascript/out_check.js")
	}
}

func TestAPIConfigUnmarshalLowercaseParamCheck(t *testing.T) {
	var config APIConfig
	if err := json.Unmarshal([]byte(`{"paramcheck":"./javascript/param_check.js"}`), &config); err != nil {
		t.Fatalf("json.Unmarshal() failed: %v", err)
	}
	if config.ParamCheck != "./javascript/param_check.js" {
		t.Fatalf("ParamCheck = %q, want %q", config.ParamCheck, "./javascript/param_check.js")
	}
}

func TestAPIConfigUnmarshalLowercaseOutCheck(t *testing.T) {
	var config APIConfig
	if err := json.Unmarshal([]byte(`{"outcheck":"./javascript/out_check.js"}`), &config); err != nil {
		t.Fatalf("json.Unmarshal() failed: %v", err)
	}
	if config.OutCheck != "./javascript/out_check.js" {
		t.Fatalf("OutCheck = %q, want %q", config.OutCheck, "./javascript/out_check.js")
	}
}

func TestResolveServiceFilePathsDefaultsToExecDir(t *testing.T) {
	execDir := t.TempDir()
	writeTestFile(t, filepath.Join(execDir, "api.json"), "{}")
	writeTestFile(t, filepath.Join(execDir, "config.json"), "{}")

	paths, err := resolveServiceFilePaths(execDir, nil)
	if err != nil {
		t.Fatalf("resolveServiceFilePaths() error = %v", err)
	}
	if paths.API.Path != filepath.Join(execDir, "api.json") {
		t.Fatalf("API path = %q, want %q", paths.API.Path, filepath.Join(execDir, "api.json"))
	}
	if paths.API.Source != "default" {
		t.Fatalf("API source = %q, want default", paths.API.Source)
	}
	if paths.Config.Path != filepath.Join(execDir, "config.json") {
		t.Fatalf("Config path = %q, want %q", paths.Config.Path, filepath.Join(execDir, "config.json"))
	}
	if paths.Config.Source != "default" {
		t.Fatalf("Config source = %q, want default", paths.Config.Source)
	}
}

func TestResolveServiceFilePathsCLIOverridesEnvironment(t *testing.T) {
	execDir := t.TempDir()
	envDir := t.TempDir()
	cliDir := t.TempDir()
	writeTestFile(t, filepath.Join(execDir, "api.json"), "{}")
	writeTestFile(t, filepath.Join(execDir, "config.json"), "{}")
	writeTestFile(t, filepath.Join(envDir, "api.json"), "{}")
	writeTestFile(t, filepath.Join(envDir, "config.json"), "{}")
	writeTestFile(t, filepath.Join(cliDir, "api.json"), "{}")
	writeTestFile(t, filepath.Join(cliDir, "config.json"), "{}")
	t.Setenv("NYAN_API_PATH", filepath.Join(envDir, "api.json"))
	t.Setenv("NYAN_CONFIG_PATH", filepath.Join(envDir, "config.json"))

	paths, err := resolveServiceFilePaths(execDir, []string{
		"--api", filepath.Join(cliDir, "api.json"),
		"--config", filepath.Join(cliDir, "config.json"),
	})
	if err != nil {
		t.Fatalf("resolveServiceFilePaths() error = %v", err)
	}
	if paths.API.Path != filepath.Join(cliDir, "api.json") {
		t.Fatalf("API path = %q, want CLI path", paths.API.Path)
	}
	if paths.API.Source != "--api" {
		t.Fatalf("API source = %q, want --api", paths.API.Source)
	}
	if paths.Config.Path != filepath.Join(cliDir, "config.json") {
		t.Fatalf("Config path = %q, want CLI path", paths.Config.Path)
	}
	if paths.Config.Source != "--config" {
		t.Fatalf("Config source = %q, want --config", paths.Config.Source)
	}
}

func TestResolveServiceFilePathsUsesEnvironmentBeforeDefault(t *testing.T) {
	execDir := t.TempDir()
	envDir := t.TempDir()
	writeTestFile(t, filepath.Join(execDir, "api.json"), "{}")
	writeTestFile(t, filepath.Join(execDir, "config.json"), "{}")
	writeTestFile(t, filepath.Join(envDir, "api.json"), "{}")
	writeTestFile(t, filepath.Join(envDir, "config.json"), "{}")
	t.Setenv("NYAN_API_PATH", filepath.Join(envDir, "api.json"))
	t.Setenv("NYAN_CONFIG_PATH", filepath.Join(envDir, "config.json"))

	paths, err := resolveServiceFilePaths(execDir, nil)
	if err != nil {
		t.Fatalf("resolveServiceFilePaths() error = %v", err)
	}
	if paths.API.Path != filepath.Join(envDir, "api.json") {
		t.Fatalf("API path = %q, want env path", paths.API.Path)
	}
	if paths.API.Source != "NYAN_API_PATH" {
		t.Fatalf("API source = %q, want NYAN_API_PATH", paths.API.Source)
	}
	if paths.Config.Path != filepath.Join(envDir, "config.json") {
		t.Fatalf("Config path = %q, want env path", paths.Config.Path)
	}
	if paths.Config.Source != "NYAN_CONFIG_PATH" {
		t.Fatalf("Config source = %q, want NYAN_CONFIG_PATH", paths.Config.Source)
	}
}

func TestResolveServiceFilePathsResolvesRelativeCLIPaths(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	execDir := t.TempDir()
	writeTestFile(t, filepath.Join(cwd, "api.json"), "{}")
	writeTestFile(t, filepath.Join(cwd, "config.json"), "{}")

	paths, err := resolveServiceFilePaths(execDir, []string{"--api", "./api.json", "--config", "./config.json"})
	if err != nil {
		t.Fatalf("resolveServiceFilePaths() error = %v", err)
	}
	if paths.API.Path != filepath.Join(cwd, "api.json") {
		t.Fatalf("API path = %q, want %q", paths.API.Path, filepath.Join(cwd, "api.json"))
	}
	if paths.Config.Path != filepath.Join(cwd, "config.json") {
		t.Fatalf("Config path = %q, want %q", paths.Config.Path, filepath.Join(cwd, "config.json"))
	}
}

func TestResolveServiceFilePathsReportsMissingFileWithSource(t *testing.T) {
	execDir := t.TempDir()
	configPath := filepath.Join(execDir, "config.json")
	writeTestFile(t, configPath, "{}")

	_, err := resolveServiceFilePaths(execDir, []string{"--api", "./missing-api.json", "--config", configPath})
	if err == nil {
		t.Fatal("resolveServiceFilePaths() error = nil, want missing file error")
	}
	if !strings.Contains(err.Error(), "api file not found:") || !strings.Contains(err.Error(), "(source: --api)") {
		t.Fatalf("error = %q, want missing api file with --api source", err.Error())
	}
}

func TestLoadSQLFilesResolvesAPIPathsFromAPIFileDirectory(t *testing.T) {
	apiDir := t.TempDir()
	apiPath := filepath.Join(apiDir, "api.json")
	writeTestFile(t, apiPath, `{
		"list": {
			"sql": ["./sql/list.sql"],
			"path": "./public"
		},
		"scripted": {
			"script": "./javascript/script.js",
			"paramCheck": "./javascript/param_check.js",
			"outCheck": "./javascript/out_check.js"
		}
	}`)
	setTestSQLFiles(t, nil)

	files, _, err := readSQLFiles(apiPath, t.TempDir())
	if err != nil {
		t.Fatalf("readSQLFiles() error = %v", err)
	}
	setSQLFiles(files)

	apiConfig := currentSQLFiles()["list"]
	scriptConfig := currentSQLFiles()["scripted"]
	if apiConfig.SQL[0] != filepath.Join(apiDir, "sql/list.sql") {
		t.Fatalf("SQL path = %q, want api-relative path", apiConfig.SQL[0])
	}
	if scriptConfig.Script != filepath.Join(apiDir, "javascript/script.js") {
		t.Fatalf("Script path = %q, want api-relative path", scriptConfig.Script)
	}
	if scriptConfig.ParamCheck != filepath.Join(apiDir, "javascript/param_check.js") {
		t.Fatalf("ParamCheck path = %q, want api-relative path", scriptConfig.ParamCheck)
	}
	if scriptConfig.OutCheck != filepath.Join(apiDir, "javascript/out_check.js") {
		t.Fatalf("OutCheck path = %q, want api-relative path", scriptConfig.OutCheck)
	}
	if apiConfig.Path != filepath.Join(apiDir, "public") {
		t.Fatalf("Public path = %q, want api-relative path", apiConfig.Path)
	}
}

func TestDecodeSQLFilesRejectsDuplicateKeysAtEveryObjectLevel(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		wantPath string
	}{
		{
			name:     "top level",
			data:     `{"api":{},"api":{}}`,
			wantPath: `$`,
		},
		{
			name:     "API definition",
			data:     `{"api":{"description":"first","description":"second"}}`,
			wantPath: `$["api"]`,
		},
		{
			name:     "nested trigger",
			data:     `{"job":{"type":"schedule","script":"job.js","trigger":{"type":"cron","type":"other","value":"* * * * *"}}}`,
			wantPath: `$["job"]["trigger"]`,
		},
		{
			name:     "object in array",
			data:     `{"api":{"unknown":[{"value":1,"value":2}]}}`,
			wantPath: `$["api"]["unknown"][0]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeSQLFiles([]byte(tt.data), t.TempDir())
			if err == nil {
				t.Fatal("decodeSQLFiles() error = nil, want duplicate-key error")
			}
			if !strings.Contains(err.Error(), "duplicate key") || !strings.Contains(err.Error(), tt.wantPath) {
				t.Fatalf("decodeSQLFiles() error = %q, want duplicate key at %s", err, tt.wantPath)
			}
		})
	}
}

func TestDecodeSQLFilesAllowsSameKeyInDifferentObjects(t *testing.T) {
	files, err := decodeSQLFiles([]byte(`{
		"first":{"description":"one"},
		"second":{"description":"two"}
	}`), t.TempDir())
	if err != nil {
		t.Fatalf("decodeSQLFiles() error = %v", err)
	}
	if files["first"].Description != "one" || files["second"].Description != "two" {
		t.Fatalf("decoded files = %#v", files)
	}
}

func TestDecodeSQLFilesRequiresObjectDefinitions(t *testing.T) {
	for _, data := range []string{
		`{"api":null}`,
		`{"api":"invalid"}`,
		`{"api":[]}`,
	} {
		_, err := decodeSQLFiles([]byte(data), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), `definition "api" must be an object`) {
			t.Fatalf("decodeSQLFiles(%s) error = %v, want object-definition error", data, err)
		}
	}
}

func TestLoadAPIConfigFileValidatesAllDefinitionsBeforePublishing(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string
	}{
		{
			name: "API with script and SQL",
			data: `{"api":{"script":"api.js","sql":["api.sql"]}}`,
			want: "if script is set, sql cannot be specified",
		},
		{
			name: "schedule without script",
			data: `{"job":{"type":"schedule","trigger":{"type":"cron","value":"* * * * *"}}}`,
			want: "script is missing",
		},
		{
			name: "schedule with invalid cron",
			data: `{"job":{"type":"schedule","script":"job.js","trigger":{"type":"cron","value":"invalid"}}}`,
			want: "invalid cron trigger",
		},
		{
			name: "ws_client without connectURL",
			data: `{"client":{"type":"ws_client","script":"client.js"}}`,
			want: "connectURL is missing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiPath := filepath.Join(t.TempDir(), "api.json")
			writeTestFile(t, apiPath, tt.data)
			result, err := loadAPIConfigFile(apiPath)
			if err == nil {
				t.Fatalf("loadAPIConfigFile() result = %#v, want validation error", result)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("loadAPIConfigFile() error = %q, want %q", err, tt.want)
			}
		})
	}
}

func TestLoadAPIConfigFileKeepsUnknownTypeCompatibility(t *testing.T) {
	apiPath := filepath.Join(t.TempDir(), "api.json")
	writeTestFile(t, apiPath, `{"custom":{"type":"future_type","description":"kept"}}`)

	result, err := loadAPIConfigFile(apiPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	if got := result.Snapshot.Definitions["custom"]; got.Type != "future_type" || got.Description != "kept" {
		t.Fatalf("custom definition = %#v", got)
	}
}

func TestLoadAPIConfigFileBuildsValidatedBackgroundConfigs(t *testing.T) {
	apiDir := t.TempDir()
	apiPath := filepath.Join(apiDir, "api.json")
	writeTestFile(t, apiPath, `{
		"job":{"type":"schedule","script":"./job.js","trigger":{"type":"cron","value":"0 10 * * *"}},
		"client":{"type":"ws_client","script":"./client.js","connectURL":"ws://localhost:8080/events"}
	}`)

	result, err := loadAPIConfigFile(apiPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	if got := result.Schedules["job"].scriptPath; got != filepath.Join(apiDir, "job.js") {
		t.Fatalf("schedule script path = %q, want API-relative path", got)
	}
	if got := result.WSClients["client"].scriptPath; got != filepath.Join(apiDir, "client.js") {
		t.Fatalf("ws_client script path = %q, want API-relative path", got)
	}
}

func TestBackgroundCheckSettingsWarnWithoutPreventingRegistration(t *testing.T) {
	for _, background := range []struct {
		apiType, nameField, settings string
	}{
		{"schedule", "job", `"trigger":{"type":"cron","value":"0 10 * * *"}`},
		{"ws_client", "client", `"connectURL":"ws://localhost:8080/events"`},
	} {
		t.Run(background.apiType, func(t *testing.T) {
			for _, tt := range []struct {
				name   string
				fields string
				want   []string
			}{
				{"none", "", nil},
				{"input", `,"paramCheck":"missing-input.js"`, []string{"paramCheck"}},
				{"output", `,"outCheck":"missing-output.js"`, []string{"outCheck"}},
				{"both", `,"paramCheck":"missing-input.js","outCheck":"missing-output.js"`, []string{"paramCheck", "outCheck"}},
				{"legacy", `,"check":"missing-input.js"`, []string{"paramCheck"}},
				{"lowercase", `,"paramcheck":"missing-input.js","outcheck":"missing-output.js"`, []string{"paramCheck", "outCheck"}},
			} {
				t.Run(tt.name, func(t *testing.T) {
					output := captureServiceLogs(t, slog.LevelInfo)
					apiDir := t.TempDir()
					apiPath := filepath.Join(apiDir, "api.json")
					writeTestFile(t, apiPath, `{
				"background":{"type":"`+background.apiType+`","script":"background.js",`+background.settings+tt.fields+`},
				"ordinary":{"script":"api.js","paramCheck":"input.js","outCheck":"output.js"}
			}`)
					loaded, err := loadAPIConfigFile(apiPath)
					if err != nil {
						t.Fatalf("ignored checks prevented configuration loading: %v", err)
					}
					if background.apiType == "schedule" {
						job, exists := loaded.Schedules["background"]
						if !exists || job.scriptPath != filepath.Join(apiDir, "background.js") || job.trigger.Value != "0 10 * * *" {
							t.Fatalf("schedule registration changed: %#v", loaded.Schedules)
						}
					} else {
						client, exists := loaded.WSClients["background"]
						if !exists || client.scriptPath != filepath.Join(apiDir, "background.js") || client.connectURL != "ws://localhost:8080/events" {
							t.Fatalf("ws_client registration changed: %#v", loaded.WSClients)
						}
					}
					decoder := json.NewDecoder(output)
					for _, field := range tt.want {
						var record map[string]interface{}
						if err := decoder.Decode(&record); err != nil {
							t.Fatalf("missing warning for %s: %v", field, err)
						}
						if record["level"] != "WARN" || record["msg"] != background.apiType+"_check_ignored" || record[background.nameField] != "background" || record["field"] != field {
							t.Fatalf("unexpected warning: %#v", record)
						}
						message, _ := record["message"].(string)
						for _, detail := range []string{"unnecessary", "unsupported", "will not be executed", "Remove this setting"} {
							if !strings.Contains(message, detail) {
								t.Fatalf("warning omits %q: %q", detail, message)
							}
						}
					}
					var extra interface{}
					if err := decoder.Decode(&extra); err != io.EOF {
						t.Fatalf("unexpected extra log: %#v (error: %v)", extra, err)
					}
				})
			}
		})
	}
}

func TestLoadAPIConfigFileExpandsOneLevelInclude(t *testing.T) {
	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "sub")
	rootPath := filepath.Join(rootDir, "api.json")
	childPath := filepath.Join(childDir, "api.json")
	writeTestFile(t, rootPath, `{
		"health":{"sql":["./sql/health.sql"],"description":"root"},
		"sub":{"type":"include","path":"./sub/api.json"}
	}`)
	writeTestFile(t, childPath, `{
		"getItem":{"sql":["./sql/get_item.sql"],"paramCheck":"./check.js","outCheck":"./out.js","description":"child"},
		"assets":{"type":"public","path":"./public"},
		"job":{"type":"schedule","script":"./job.js","trigger":{"type":"cron","value":"0 10 * * *"}},
		"client":{"type":"ws_client","script":"./client.js","connectURL":"ws://localhost:8080/events"}
	}`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	definitions := result.Snapshot.Definitions
	if _, exists := definitions["sub"]; exists {
		t.Fatal("include definition was published as an executable API")
	}
	if got := definitions["health"].SQL[0]; got != filepath.Join(rootDir, "sql/health.sql") {
		t.Fatalf("root SQL path = %q, want root-relative path", got)
	}
	if got := definitions["sub/getItem"].SQL[0]; got != filepath.Join(childDir, "sql/get_item.sql") {
		t.Fatalf("included SQL path = %q, want child-relative path", got)
	}
	if got := definitions["sub/getItem"].ParamCheck; got != filepath.Join(childDir, "check.js") {
		t.Fatalf("included paramCheck path = %q, want child-relative path", got)
	}
	if got := definitions["sub/getItem"].OutCheck; got != filepath.Join(childDir, "out.js") {
		t.Fatalf("included outCheck path = %q, want child-relative path", got)
	}
	if got := definitions["sub/assets"].Path; got != filepath.Join(childDir, "public") {
		t.Fatalf("included public path = %q, want child-relative path", got)
	}
	if got := result.Schedules["sub/job"].scriptPath; got != filepath.Join(childDir, "job.js") {
		t.Fatalf("included schedule path = %q, want child-relative path", got)
	}
	if got := result.WSClients["sub/client"].scriptPath; got != filepath.Join(childDir, "client.js") {
		t.Fatalf("included ws_client path = %q, want child-relative path", got)
	}
	if got := result.Snapshot.Sources["health"]; got != rootPath {
		t.Fatalf("root source = %q, want %q", got, rootPath)
	}
	if got := result.Snapshot.Sources["sub/getItem"]; got != childPath {
		t.Fatalf("included source = %q, want %q", got, childPath)
	}
	if len(result.Snapshot.Files) != 2 {
		t.Fatalf("snapshot file count = %d, want 2", len(result.Snapshot.Files))
	}
	for _, path := range []string{rootPath, childPath} {
		identity, err := canonicalExistingAPIFilePath(path)
		if err != nil {
			t.Fatal(err)
		}
		state, exists := result.Snapshot.Files[path]
		if !exists || !state.Exists || state.Path != path || state.Identity != identity {
			t.Fatalf("file state for %s = %#v, exists=%t", identity, state, exists)
		}
	}
}

func TestOneLevelIncludedAPICallForms(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	childPath := filepath.Join(rootDir, "sub", "api.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"./sub/api.json"}}`)
	writeTestFile(t, childPath, `{"getItem":{"script":"./get_item.js","description":"included"}}`)
	writeTestFile(t, filepath.Join(rootDir, "sub", "get_item.js"), `JSON.stringify({api:nyanAllParams.api})`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}

	tests := []struct {
		name    string
		request *http.Request
	}{
		{name: "URL path", request: httptest.NewRequest(http.MethodGet, "/sub/getItem", nil)},
		{name: "query parameter", request: httptest.NewRequest(http.MethodGet, "/?api=sub/getItem", nil)},
		{name: "POST JSON", request: httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"api":"sub/getItem"}`))},
	}
	tests[2].request.Header.Set("Content-Type", "application/json")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handleRequestWithSnapshot(result.Snapshot, recorder, tt.request)
			if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"api":"sub/getItem"`) {
				t.Fatalf("response = status %d body %s", recorder.Code, recorder.Body.String())
			}
		})
	}

	rpcRecorder := httptest.NewRecorder()
	rpcRequest := httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","method":"sub/getItem","params":{},"id":1}`))
	handleJSONRPCWithSnapshot(result.Snapshot, rpcRecorder, rpcRequest)
	if rpcRecorder.Code != http.StatusOK || !strings.Contains(rpcRecorder.Body.String(), `"api":"sub/getItem"`) {
		t.Fatalf("JSON-RPC response = status %d body %s", rpcRecorder.Code, rpcRecorder.Body.String())
	}

	detailRecorder := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(result.Snapshot, detailRecorder, httptest.NewRequest(http.MethodGet, "/nyan/sub/getItem", nil))
	if detailRecorder.Code != http.StatusOK || !strings.Contains(detailRecorder.Body.String(), `"api":"sub/getItem"`) {
		t.Fatalf("detail response = status %d body %s", detailRecorder.Code, detailRecorder.Body.String())
	}

	listRecorder := httptest.NewRecorder()
	handleNyanWithSnapshot(result.Snapshot, listRecorder, httptest.NewRequest(http.MethodGet, "/nyan/", nil))
	if listRecorder.Code != http.StatusOK || !strings.Contains(listRecorder.Body.String(), `"sub/getItem"`) {
		t.Fatalf("API list response = status %d body %s", listRecorder.Code, listRecorder.Body.String())
	}
}

func TestOneLevelIncludedPublicAPIUsesFullMountPath(t *testing.T) {
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	childPath := filepath.Join(rootDir, "sub", "api.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"./sub/api.json"}}`)
	writeTestFile(t, childPath, `{"assets":{"type":"public","path":"./public"}}`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	apiKey, requestedPath, _, ok := findPublicAPIForPathInSnapshot(result.Snapshot, "/sub/assets/app.js")
	if !ok || apiKey != "sub/assets" || requestedPath != "app.js" {
		t.Fatalf("public match = key %q path %q ok=%t", apiKey, requestedPath, ok)
	}
}

func TestOneLevelIncludeDefinitionValidation(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string
	}{
		{name: "missing path", data: `{"sub":{"type":"include"}}`, want: "path is empty"},
		{name: "empty path", data: `{"sub":{"type":"include","path":"  "}}`, want: "path is empty"},
		{name: "non-string path", data: `{"sub":{"type":"include","path":1}}`, want: "cannot unmarshal number"},
		{name: "SQL mixed in", data: `{"sub":{"type":"include","path":"child.json","sql":["query.sql"]}}`, want: `unsupported field "sql"`},
		{name: "description mixed in", data: `{"sub":{"type":"include","path":"child.json","description":"ambiguous"}}`, want: `unsupported field "description"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rootPath := filepath.Join(t.TempDir(), "api.json")
			writeTestFile(t, rootPath, tt.data)
			_, err := loadAPIConfigFile(rootPath)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("loadAPIConfigFile() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestOneLevelIncludeRejectsInvalidMountNames(t *testing.T) {
	for _, mountName := range []string{"", ".", "..", "sub/admin", " sub", "sub "} {
		t.Run(fmt.Sprintf("mount_%q", mountName), func(t *testing.T) {
			rootDir := t.TempDir()
			rootPath := filepath.Join(rootDir, "api.json")
			writeTestFile(t, filepath.Join(rootDir, "child.json"), `{}`)
			writeTestFile(t, rootPath, fmt.Sprintf(`{%q:{"type":"include","path":"child.json"}}`, mountName))
			_, err := loadAPIConfigFile(rootPath)
			if err == nil || !strings.Contains(err.Error(), "invalid include mount name") {
				t.Fatalf("loadAPIConfigFile() error = %v, want invalid mount error", err)
			}
		})
	}
}

func TestOneLevelIncludeFileValidation(t *testing.T) {
	tests := []struct {
		name       string
		childSetup func(t *testing.T, path string)
		want       string
	}{
		{name: "missing file", want: "file not found"},
		{
			name: "directory",
			childSetup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: "not a regular file",
		},
		{
			name: "invalid JSON",
			childSetup: func(t *testing.T, path string) {
				writeTestFile(t, path, `{"broken":`)
			},
			want: "decode api JSON",
		},
		{
			name: "non-object JSON",
			childSetup: func(t *testing.T, path string) {
				writeTestFile(t, path, `[]`)
			},
			want: "top-level value must be an object",
		},
		{
			name: "duplicate child key",
			childSetup: func(t *testing.T, path string) {
				writeTestFile(t, path, `{"item":{"description":"first"},"item":{"description":"second"}}`)
			},
			want: "duplicate key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rootDir := t.TempDir()
			rootPath := filepath.Join(rootDir, "api.json")
			childPath := filepath.Join(rootDir, "child.json")
			writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
			if tt.childSetup != nil {
				tt.childSetup(t, childPath)
			}
			_, err := loadAPIConfigFile(rootPath)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("loadAPIConfigFile() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestIncludeRejectsMountNamespaceCollision(t *testing.T) {
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	writeTestFile(t, rootPath, `{
		"sub/item":{"description":"direct"},
		"sub":{"type":"include","path":"child.json"}
	}`)
	writeTestFile(t, filepath.Join(rootDir, "child.json"), `{"item":{"description":"included"}}`)

	_, err := loadAPIConfigFile(rootPath)
	if err == nil || !strings.Contains(err.Error(), `API name "sub/item" conflicts with mount namespace "sub"`) {
		t.Fatalf("loadAPIConfigFile() error = %v, want mount namespace collision", err)
	}
}

func TestOneLevelIncludeAllowsSameFileAtDifferentMounts(t *testing.T) {
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	childPath := filepath.Join(rootDir, "child.json")
	writeTestFile(t, rootPath, `{
		"first":{"type":"include","path":"child.json"},
		"second":{"type":"include","path":"./child.json"}
	}`)
	writeTestFile(t, childPath, `{"item":{"description":"shared"}}`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	for _, name := range []string{"first/item", "second/item"} {
		if result.Snapshot.Definitions[name].Description != "shared" {
			t.Fatalf("definition %q was not expanded", name)
		}
	}
	if len(result.Snapshot.Files) != 2 {
		t.Fatalf("physical file count = %d, want root and deduplicated child", len(result.Snapshot.Files))
	}
}

func TestLoadAPIConfigFileExpandsMultiLevelInclude(t *testing.T) {
	rootDir := t.TempDir()
	subDir := filepath.Join(rootDir, "sub")
	adminDir := filepath.Join(subDir, "admin")
	rootPath := filepath.Join(rootDir, "api.json")
	subPath := filepath.Join(subDir, "api.json")
	adminPath := filepath.Join(adminDir, "api.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"./sub/api.json"}}`)
	writeTestFile(t, subPath, `{
		"getItem":{"sql":["./sql/get_item.sql"]},
		"admin":{"type":"include","path":"./admin/api.json"}
	}`)
	writeTestFile(t, adminPath, `{
		"getUser":{"script":"./get_user.js","description":"nested"},
		"job":{"type":"schedule","script":"./job.js","trigger":{"type":"cron","value":"0 10 * * *"}}
	}`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	if got := result.Snapshot.Definitions["sub/getItem"].SQL[0]; got != filepath.Join(subDir, "sql/get_item.sql") {
		t.Fatalf("second-level SQL path = %q, want sub-file-relative path", got)
	}
	if got := result.Snapshot.Definitions["sub/admin/getUser"].Script; got != filepath.Join(adminDir, "get_user.js") {
		t.Fatalf("third-level script path = %q, want admin-file-relative path", got)
	}
	if got := result.Snapshot.Sources["sub/admin/getUser"]; got != adminPath {
		t.Fatalf("nested source = %q, want %q", got, adminPath)
	}
	if got := result.Schedules["sub/admin/job"].scriptPath; got != filepath.Join(adminDir, "job.js") {
		t.Fatalf("nested schedule path = %q, want admin-file-relative path", got)
	}
	if len(result.Snapshot.Files) != 3 {
		t.Fatalf("physical file count = %d, want 3", len(result.Snapshot.Files))
	}
}

func TestNyanListsIncludedAPIsAsFlatCompleteNames(t *testing.T) {
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	subPath := filepath.Join(rootDir, "sub", "api.json")
	adminPath := filepath.Join(rootDir, "sub", "admin", "api.json")
	writeTestFile(t, rootPath, `{
		"health":{"description":"root"},
		"legacy/path":{"description":"legacy"},
		"sub":{"type":"include","path":"./sub/api.json"}
	}`)
	writeTestFile(t, subPath, `{
		"getItem":{"description":"item"},
		"assets":{"type":"public","path":"./public"},
		"admin":{"type":"include","path":"./admin/api.json"}
	}`)
	writeTestFile(t, adminPath, `{
		"getUser":{"description":"user"},
		"job":{"type":"schedule","script":"./job.js","trigger":{"type":"cron","value":"0 10 * * *"}}
	}`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	recorder := httptest.NewRecorder()
	handleNyanWithSnapshot(result.Snapshot, recorder, httptest.NewRequest(http.MethodGet, "/nyan/", nil))

	var response NyanResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	want := map[string]APIDetails{
		"health":            {Description: "root"},
		"legacy/path":       {Description: "legacy"},
		"sub/getItem":       {Description: "item"},
		"sub/admin/getUser": {Description: "user"},
	}
	if !reflect.DeepEqual(response.Apis, want) {
		t.Fatalf("apis = %#v, want %#v", response.Apis, want)
	}
	var rawResponse map[string]interface{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &rawResponse); err != nil {
		t.Fatal(err)
	}
	if _, exists := rawResponse["apiTree"]; exists {
		t.Fatalf("response unexpectedly contains apiTree: %s", recorder.Body.String())
	}
}

func TestMultiLevelIncludedAPIPathCalls(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	subPath := filepath.Join(rootDir, "sub", "api.json")
	adminPath := filepath.Join(rootDir, "sub", "admin", "api.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"./sub/api.json"}}`)
	writeTestFile(t, subPath, `{"admin":{"type":"include","path":"./admin/api.json"}}`)
	writeTestFile(t, adminPath, `{"getUser":{"script":"./get_user.js"}}`)
	writeTestFile(t, filepath.Join(rootDir, "sub", "admin", "get_user.js"), `JSON.stringify({api:nyanAllParams.api})`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/sub/admin/getUser", nil),
		httptest.NewRequest(http.MethodGet, "/?api=sub/admin/getUser", nil),
	} {
		recorder := httptest.NewRecorder()
		handleRequestWithSnapshot(result.Snapshot, recorder, request)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"api":"sub/admin/getUser"`) {
			t.Fatalf("response = status %d body %s", recorder.Code, recorder.Body.String())
		}
	}
}

func TestIncludeCycleDetection(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		rootPath := filepath.Join(t.TempDir(), "api.json")
		writeTestFile(t, rootPath, `{"self":{"type":"include","path":"./api.json"}}`)
		_, err := loadAPIConfigFile(rootPath)
		if err == nil || !strings.Contains(err.Error(), "include cycle detected:") || strings.Count(err.Error(), rootPath) != 2 {
			t.Fatalf("loadAPIConfigFile() error = %v, want direct cycle path", err)
		}
	})

	t.Run("indirect", func(t *testing.T) {
		rootDir := t.TempDir()
		rootPath := filepath.Join(rootDir, "api.json")
		subPath := filepath.Join(rootDir, "sub", "api.json")
		adminPath := filepath.Join(rootDir, "sub", "admin", "api.json")
		writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"./sub/api.json"}}`)
		writeTestFile(t, subPath, `{"admin":{"type":"include","path":"./admin/api.json"}}`)
		writeTestFile(t, adminPath, `{"root":{"type":"include","path":"../../api.json"}}`)

		_, err := loadAPIConfigFile(rootPath)
		if err == nil || !strings.Contains(err.Error(), "include cycle detected:") {
			t.Fatalf("loadAPIConfigFile() error = %v, want indirect cycle", err)
		}
		for _, path := range []string{rootPath, subPath, adminPath} {
			if !strings.Contains(err.Error(), path) {
				t.Fatalf("cycle error = %q, want path %s", err, path)
			}
		}
		if strings.Count(err.Error(), rootPath) != 2 {
			t.Fatalf("cycle error = %q, want repeated root path", err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		rootDir := t.TempDir()
		rootPath := filepath.Join(rootDir, "api.json")
		aliasPath := filepath.Join(rootDir, "alias.json")
		writeTestFile(t, rootPath, `{"alias":{"type":"include","path":"./alias.json"}}`)
		if err := os.Symlink(rootPath, aliasPath); err != nil {
			t.Skipf("symlink is unavailable: %v", err)
		}
		_, err := loadAPIConfigFile(rootPath)
		if err == nil || !strings.Contains(err.Error(), "include cycle detected:") || !strings.Contains(err.Error(), aliasPath) {
			t.Fatalf("loadAPIConfigFile() error = %v, want symlink cycle", err)
		}
	})
}

func TestNestedMountNamespaceCollision(t *testing.T) {
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	childPath := filepath.Join(rootDir, "child.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{
		"admin/getUser":{"description":"direct"},
		"admin":{"type":"include","path":"admin.json"}
	}`)
	writeTestFile(t, filepath.Join(rootDir, "admin.json"), `{}`)

	_, err := loadAPIConfigFile(rootPath)
	if err == nil || !strings.Contains(err.Error(), `API name "admin/getUser" conflicts with mount namespace "admin"`) {
		t.Fatalf("loadAPIConfigFile() error = %v, want nested namespace collision", err)
	}
}

func TestMountNamespaceDoesNotBlockOtherSlashNames(t *testing.T) {
	rootDir := t.TempDir()
	rootPath := filepath.Join(rootDir, "api.json")
	writeTestFile(t, rootPath, `{
		"legacy/path":{"description":"legacy"},
		"submarine/item":{"description":"separate prefix"},
		"sub":{"type":"include","path":"child.json"}
	}`)
	writeTestFile(t, filepath.Join(rootDir, "child.json"), `{"item":{"description":"included"}}`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	for _, name := range []string{"legacy/path", "submarine/item", "sub/item"} {
		if _, exists := result.Snapshot.Definitions[name]; !exists {
			t.Fatalf("definition %q is missing", name)
		}
	}
}

func TestParseAPIHotReloadInterval(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{name: "default", value: "", want: time.Second},
		{name: "duration", value: "250ms", want: 250 * time.Millisecond},
		{name: "invalid", value: "later", wantErr: true},
		{name: "zero", value: "0s", wantErr: true},
		{name: "negative", value: "-1s", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseAPIHotReloadInterval(tt.value)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseAPIHotReloadInterval(%q) error = nil, want error", tt.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseAPIHotReloadInterval(%q) error = %v", tt.value, err)
			}
			if got != tt.want {
				t.Fatalf("parseAPIHotReloadInterval(%q) = %s, want %s", tt.value, got, tt.want)
			}
		})
	}
}

func TestConfigAPIHotReloadDefaultsAndOverrides(t *testing.T) {
	tests := []struct {
		name string
		data string
		want APIHotReloadConfig
	}{
		{
			name: "omitted",
			data: `{}`,
			want: APIHotReloadConfig{Enabled: true, Interval: "1s"},
		},
		{
			name: "explicitly disabled",
			data: `{"APIHotReload":{"Enabled":false}}`,
			want: APIHotReloadConfig{Enabled: false, Interval: "1s"},
		},
		{
			name: "custom interval",
			data: `{"APIHotReload":{"Enabled":true,"Interval":"2s"}}`,
			want: APIHotReloadConfig{Enabled: true, Interval: "2s"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got Config
			applyConfigDefaults(&got)
			if err := json.Unmarshal([]byte(tt.data), &got); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if got.APIHotReload != tt.want {
				t.Fatalf("APIHotReload = %#v, want %#v", got.APIHotReload, tt.want)
			}
		})
	}
}

func TestReloadSQLFilesIfChangedAppliesHTTPChanges(t *testing.T) {
	apiDir := t.TempDir()
	apiPath := filepath.Join(apiDir, "api.json")
	writeTestFile(t, apiPath, `{"old":{"description":"old"}}`)

	initialFiles, initialHash, err := readSQLFiles(apiPath, apiDir)
	if err != nil {
		t.Fatalf("readSQLFiles() error = %v", err)
	}
	setTestSQLFiles(t, initialFiles)
	writeTestFile(t, apiPath, `{"new":{"description":"new"}}`)

	observedHash, reloaded, err := reloadSQLFilesIfChanged(apiPath, apiDir, initialHash)
	if err != nil {
		t.Fatalf("reloadSQLFilesIfChanged() error = %v", err)
	}
	if !reloaded {
		t.Fatal("reloadSQLFilesIfChanged() reloaded = false, want true")
	}
	if observedHash == initialHash {
		t.Fatal("observed hash was not updated")
	}
	files := currentSQLFiles()
	if _, exists := files["old"]; exists {
		t.Fatal("old API remains after reload")
	}
	if files["new"].Description != "new" {
		t.Fatalf("new API = %#v, want updated definition", files["new"])
	}
}

func TestReloadSQLFilesIfChangedKeepsCurrentDefinitionOnInvalidJSON(t *testing.T) {
	apiDir := t.TempDir()
	apiPath := filepath.Join(apiDir, "api.json")
	writeTestFile(t, apiPath, `{"current":{"description":"active"}}`)

	initialFiles, initialHash, err := readSQLFiles(apiPath, apiDir)
	if err != nil {
		t.Fatalf("readSQLFiles() error = %v", err)
	}
	setTestSQLFiles(t, initialFiles)
	writeTestFile(t, apiPath, `{"broken":`)

	observedHash, reloaded, err := reloadSQLFilesIfChanged(apiPath, apiDir, initialHash)
	if err == nil {
		t.Fatal("reloadSQLFilesIfChanged() error = nil, want JSON error")
	}
	if reloaded {
		t.Fatal("reloadSQLFilesIfChanged() reloaded = true, want false")
	}
	if observedHash == initialHash {
		t.Fatal("invalid content was not recorded as observed")
	}
	if currentSQLFiles()["current"].Description != "active" {
		t.Fatal("current API definition changed after invalid JSON")
	}

	secondHash, reloaded, err := reloadSQLFilesIfChanged(apiPath, apiDir, observedHash)
	if err != nil {
		t.Fatalf("unchanged invalid content was parsed again: %v", err)
	}
	if reloaded || secondHash != observedHash {
		t.Fatal("unchanged invalid content should be skipped")
	}
}

func TestReloadSQLFilesIfChangedRejectsDuplicateKeys(t *testing.T) {
	apiDir := t.TempDir()
	apiPath := filepath.Join(apiDir, "api.json")
	writeTestFile(t, apiPath, `{"current":{"description":"active"}}`)

	initialFiles, initialHash, err := readSQLFiles(apiPath, apiDir)
	if err != nil {
		t.Fatalf("readSQLFiles() error = %v", err)
	}
	setTestSQLFiles(t, initialFiles)
	writeTestFile(t, apiPath, `{"replacement":{"description":"first"},"replacement":{"description":"second"}}`)

	observedHash, reloaded, err := reloadSQLFilesIfChanged(apiPath, apiDir, initialHash)
	if err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("reloadSQLFilesIfChanged() error = %v, want duplicate-key error", err)
	}
	if reloaded {
		t.Fatal("reloadSQLFilesIfChanged() reloaded = true, want false")
	}
	if currentSQLFiles()["current"].Description != "active" {
		t.Fatal("current API definition changed after duplicate-key error")
	}

	secondHash, reloaded, err := reloadSQLFilesIfChanged(apiPath, apiDir, observedHash)
	if err != nil || reloaded || secondHash != observedHash {
		t.Fatalf("unchanged duplicate content should be skipped: hash=%x reloaded=%t err=%v", secondHash, reloaded, err)
	}
}

func TestReloadSQLFilesIfChangedAppliesBackgroundChanges(t *testing.T) {
	tests := []struct {
		name    string
		initial string
		changed string
	}{
		{
			name:    "schedule",
			initial: `{"job":{"type":"schedule","script":"./job.js","trigger":{"type":"cron","value":"0 10 * * *"}},"api":{"description":"old"}}`,
			changed: `{"job":{"type":"schedule","script":"./job.js","trigger":{"type":"cron","value":"0 11 * * *"}},"api":{"description":"new"}}`,
		},
		{
			name:    "ws_client",
			initial: `{"client":{"type":"ws_client","script":"./client.js","connectURL":"ws://localhost:8080/old"},"api":{"description":"old"}}`,
			changed: `{"client":{"type":"ws_client","script":"./client.js","connectURL":"ws://localhost:8080/new"},"api":{"description":"new"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiDir := t.TempDir()
			apiPath := filepath.Join(apiDir, "api.json")
			writeTestFile(t, apiPath, tt.initial)
			initialFiles, initialHash, err := readSQLFiles(apiPath, apiDir)
			if err != nil {
				t.Fatalf("readSQLFiles() error = %v", err)
			}
			setTestSQLFiles(t, initialFiles)
			writeTestFile(t, apiPath, tt.changed)

			_, reloaded, err := reloadSQLFilesIfChanged(apiPath, apiDir, initialHash)
			if err != nil {
				t.Fatalf("reloadSQLFilesIfChanged() error = %v", err)
			}
			if !reloaded {
				t.Fatal("reloadSQLFilesIfChanged() reloaded = false, want true")
			}
			if currentSQLFiles()["api"].Description != "new" {
				t.Fatal("HTTP API change was not applied with background change")
			}
		})
	}
}

func TestReloadSQLFilesIfChangedRejectsInvalidBackgroundConfig(t *testing.T) {
	tests := []struct {
		name      string
		candidate string
	}{
		{
			name:      "schedule without script",
			candidate: `{"job":{"type":"schedule","trigger":{"type":"cron","value":"0 10 * * *"}}}`,
		},
		{
			name:      "ws_client without connectURL",
			candidate: `{"client":{"type":"ws_client","script":"./client.js"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiDir := t.TempDir()
			apiPath := filepath.Join(apiDir, "api.json")
			writeTestFile(t, apiPath, `{"current":{"description":"active"}}`)
			initialFiles, initialHash, err := readSQLFiles(apiPath, apiDir)
			if err != nil {
				t.Fatalf("readSQLFiles() error = %v", err)
			}
			setTestSQLFiles(t, initialFiles)
			writeTestFile(t, apiPath, tt.candidate)

			_, reloaded, err := reloadSQLFilesIfChanged(apiPath, apiDir, initialHash)
			if err == nil {
				t.Fatal("reloadSQLFilesIfChanged() error = nil, want validation error")
			}
			if reloaded {
				t.Fatal("reloadSQLFilesIfChanged() reloaded = true, want false")
			}
			if currentSQLFiles()["current"].Description != "active" {
				t.Fatal("current API definition changed after invalid background config")
			}
		})
	}
}

func TestReloadAPIConfigGraphDetectsNestedIncludeChanges(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	grandchildPath := filepath.Join(apiDir, "grandchild.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"local":{"description":"old child"},"admin":{"type":"include","path":"grandchild.json"}}`)
	writeTestFile(t, grandchildPath, `{"user":{"description":"old grandchild"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, childPath, `{"local":{"description":"new child"},"admin":{"type":"include","path":"grandchild.json"}}`)
	writeTestFile(t, grandchildPath, `{"user":{"description":"new grandchild"}}`)

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil {
		t.Fatalf("reloadAPIConfigGraphIfChanged() error = %v", err)
	}
	if !reloaded {
		t.Fatal("reloadAPIConfigGraphIfChanged() reloaded = false, want true")
	}
	if len(observed) != 3 {
		t.Fatalf("observed file count = %d, want 3", len(observed))
	}
	if got := currentSQLFiles()["sub/local"].Description; got != "new child" {
		t.Fatalf("sub/local description = %q, want new child", got)
	}
	if got := currentSQLFiles()["sub/admin/user"].Description; got != "new grandchild" {
		t.Fatalf("sub/admin/user description = %q, want new grandchild", got)
	}
}

func TestReloadAPIConfigGraphUpdatesWatchedFilesAfterIncludeAddAndRemove(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"health":{"description":"ok"}}`)
	writeTestFile(t, childPath, `{"item":{"description":"included"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, rootPath, `{"health":{"description":"ok"},"sub":{"type":"include","path":"child.json"}}`)

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("add include reload: reloaded=%t err=%v", reloaded, err)
	}
	if len(observed) != 2 {
		t.Fatalf("file count after add = %d, want 2", len(observed))
	}
	if _, exists := currentSQLFiles()["sub/item"]; !exists {
		t.Fatal("included API was not published")
	}

	writeTestFile(t, rootPath, `{"health":{"description":"ok"}}`)
	observed, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("remove include reload: reloaded=%t err=%v", reloaded, err)
	}
	if len(observed) != 1 {
		t.Fatalf("file count after remove = %d, want 1", len(observed))
	}
	if _, exists := currentSQLFiles()["sub/item"]; exists {
		t.Fatal("removed included API remains published")
	}
}

func TestReloadAPIConfigGraphUpdatesWatchedFilesFromNestedInclude(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	grandchildPath := filepath.Join(apiDir, "grandchild.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"local":{"description":"local"}}`)
	writeTestFile(t, grandchildPath, `{"user":{"description":"nested"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, childPath, `{"local":{"description":"local"},"admin":{"type":"include","path":"grandchild.json"}}`)

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("nested include add reload: reloaded=%t err=%v", reloaded, err)
	}
	if len(observed) != 3 {
		t.Fatalf("file count after nested add = %d, want 3", len(observed))
	}
	if _, exists := currentSQLFiles()["sub/admin/user"]; !exists {
		t.Fatal("nested included API was not published")
	}

	writeTestFile(t, childPath, `{"local":{"description":"local"}}`)
	observed, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("nested include remove reload: reloaded=%t err=%v", reloaded, err)
	}
	if len(observed) != 2 {
		t.Fatalf("file count after nested remove = %d, want 2", len(observed))
	}
	if _, exists := currentSQLFiles()["sub/admin/user"]; exists {
		t.Fatal("removed nested API remains published")
	}
}

func TestReloadAPIConfigGraphPublishesChangedSourceWithSameDefinitions(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	firstPath := filepath.Join(apiDir, "first.json")
	secondPath := filepath.Join(apiDir, "second.json")
	definition := `{"item":{"description":"same"}}`
	writeTestFile(t, firstPath, definition)
	writeTestFile(t, secondPath, definition)
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"first.json"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"second.json"}}`)

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil {
		t.Fatalf("reloadAPIConfigGraphIfChanged() error = %v", err)
	}
	if !reloaded {
		t.Fatal("source-only change was not published")
	}
	if got := currentAPISnapshot().Sources["sub/item"]; got != secondPath {
		t.Fatalf("source = %q, want %q", got, secondPath)
	}
	if _, exists := observed[secondPath]; !exists {
		t.Fatal("new include file is not in the watched set")
	}
}

func TestVerifyAPIFileStatesRejectsChangesAfterLoad(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"item":{"description":"old"}}`)

	loaded := loadTestAPIConfig(t, rootPath)
	writeTestFile(t, childPath, `{"item":{"description":"new"}}`)
	if err := verifyAPIFileStates(loaded.Snapshot.Files); err == nil {
		t.Fatal("verifyAPIFileStates() error = nil, want concurrent-change error")
	}
}

func TestReloadAPIConfigGraphWatchesMissingCandidateIncludeUntilCreated(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"health":{"description":"active"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, rootPath, `{"health":{"description":"candidate"},"sub":{"type":"include","path":"child.json"}}`)

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err == nil || !strings.Contains(err.Error(), "file not found") {
		t.Fatalf("missing include error = %v, want file-not-found error", err)
	}
	if reloaded {
		t.Fatal("invalid candidate was published")
	}
	if got := currentSQLFiles()["health"].Description; got != "active" {
		t.Fatalf("active snapshot changed to %q", got)
	}
	missingState, exists := observed[childPath]
	if !exists || missingState.Exists || missingState.Error != "not_found" {
		t.Fatalf("missing include state = %#v, exists=%t", missingState, exists)
	}

	unchanged, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || reloaded {
		t.Fatalf("unchanged failed candidate was retried: reloaded=%t err=%v", reloaded, err)
	}
	if !reflect.DeepEqual(unchanged, observed) {
		t.Fatal("unchanged failed candidate altered the watched state")
	}

	writeTestFile(t, childPath, `{"item":{"description":"created"}}`)
	observed, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("created include reload: reloaded=%t err=%v", reloaded, err)
	}
	if got := currentSQLFiles()["sub/item"].Description; got != "created" {
		t.Fatalf("created include description = %q", got)
	}
	if len(observed) != 2 {
		t.Fatalf("successful watched file count = %d, want 2", len(observed))
	}
}

func TestReloadAPIConfigGraphWatchesMissingNestedCandidateInclude(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	grandchildPath := filepath.Join(apiDir, "grandchild.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"local":{"description":"active"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, childPath, `{"local":{"description":"candidate"},"admin":{"type":"include","path":"grandchild.json"}}`)

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err == nil || reloaded {
		t.Fatalf("missing nested include: reloaded=%t err=%v", reloaded, err)
	}
	if _, exists := observed[grandchildPath]; !exists {
		t.Fatal("missing nested include was not retained in watched files")
	}
	if got := currentSQLFiles()["sub/local"].Description; got != "active" {
		t.Fatalf("active nested definition changed to %q", got)
	}

	writeTestFile(t, grandchildPath, `{"user":{"description":"created"}}`)
	observed, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("created nested include reload: reloaded=%t err=%v", reloaded, err)
	}
	if len(observed) != 3 {
		t.Fatalf("successful watched file count = %d, want 3", len(observed))
	}
	if _, exists := currentSQLFiles()["sub/admin/user"]; !exists {
		t.Fatal("created nested API was not published")
	}
}

func TestReloadAPIConfigGraphWatchesInvalidCandidateIncludeUntilCorrected(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"health":{"description":"active"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"broken":`)

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err == nil || reloaded {
		t.Fatalf("invalid include reload: reloaded=%t err=%v", reloaded, err)
	}
	invalidState, exists := observed[childPath]
	if !exists || !invalidState.Exists || invalidState.Hash == ([sha256.Size]byte{}) {
		t.Fatalf("invalid include state = %#v, exists=%t", invalidState, exists)
	}
	if _, exists := currentSQLFiles()["health"]; !exists {
		t.Fatal("active snapshot was replaced after invalid include JSON")
	}

	writeTestFile(t, childPath, `{"item":{"description":"corrected"}}`)
	_, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("corrected include reload: reloaded=%t err=%v", reloaded, err)
	}
	if got := currentSQLFiles()["sub/item"].Description; got != "corrected" {
		t.Fatalf("corrected description = %q", got)
	}
}

func TestReloadAPIConfigGraphKeepsDeletedActiveIncludeWatched(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"item":{"description":"active"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	if err := os.Remove(childPath); err != nil {
		t.Fatal(err)
	}

	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err == nil || reloaded {
		t.Fatalf("deleted include reload: reloaded=%t err=%v", reloaded, err)
	}
	if _, exists := currentSQLFiles()["sub/item"]; !exists {
		t.Fatal("active API was removed after include deletion")
	}
	missingState, exists := observed[childPath]
	if !exists || missingState.Exists || missingState.Error != "not_found" {
		t.Fatalf("deleted include state = %#v, exists=%t", missingState, exists)
	}

	writeTestFile(t, childPath, `{"item":{"description":"restored"}}`)
	_, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("restored include reload: reloaded=%t err=%v", reloaded, err)
	}
	if got := currentSQLFiles()["sub/item"].Description; got != "restored" {
		t.Fatalf("restored description = %q", got)
	}
}

func TestAPIFileStatesFingerprintIsDeterministicAndStateSensitive(t *testing.T) {
	first := map[string]APIFileState{
		"/b.json": {Path: "/b.json", Exists: false, Error: "not_found"},
		"/a.json": {Path: "/a.json", Exists: true, Hash: [sha256.Size]byte{1}},
	}
	second := map[string]APIFileState{
		"/a.json": {Path: "/a.json", Exists: true, Hash: [sha256.Size]byte{1}},
		"/b.json": {Path: "/b.json", Exists: false, Error: "not_found"},
	}
	if apiFileStatesFingerprint(first) != apiFileStatesFingerprint(second) {
		t.Fatal("fingerprint depends on map iteration order")
	}
	changed := cloneAPIFileStates(second)
	changed["/b.json"] = APIFileState{Path: "/b.json", Exists: true, Hash: [sha256.Size]byte{2}}
	if apiFileStatesFingerprint(first) == apiFileStatesFingerprint(changed) {
		t.Fatal("fingerprint did not change with file state")
	}
	retargeted := cloneAPIFileStates(first)
	state := retargeted["/a.json"]
	state.Identity = "/new-target.json"
	retargeted["/a.json"] = state
	if apiFileStatesFingerprint(first) == apiFileStatesFingerprint(retargeted) {
		t.Fatal("fingerprint did not change with symlink target")
	}
}

func TestIncludedScheduleHotReloadUpdatesAndStopsWithMount(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"job":{"type":"schedule","script":"job-v1.js","trigger":{"type":"cron","value":"0 0 1 1 *"}}}`)

	initial := loadTestAPIConfig(t, rootPath)
	oldSnapshot := currentAPISnapshot()
	oldBackgroundRuntimes := backgroundRuntimes
	manager := newBackgroundRuntimeManager()
	setAPISnapshot(initial.Snapshot)
	backgroundRuntimes = manager
	manager.reconcile(initial.Snapshot.Schedules, initial.Snapshot.WSClients)
	t.Cleanup(func() {
		manager.reconcile(nil, nil)
		backgroundRuntimes = oldBackgroundRuntimes
		setAPISnapshot(oldSnapshot)
	})

	manager.mu.Lock()
	runtime := manager.schedules["sub/job"]
	manager.mu.Unlock()
	if runtime == nil {
		t.Fatal("included schedule was not started with its full name")
	}

	writeTestFile(t, childPath, `{"job":{"type":"schedule","script":"job-v2.js","trigger":{"type":"cron","value":"0 0 2 1 *"}}}`)
	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("schedule update reload: reloaded=%t err=%v", reloaded, err)
	}
	manager.mu.Lock()
	updatedRuntime := manager.schedules["sub/job"]
	manager.mu.Unlock()
	if updatedRuntime != runtime {
		t.Fatal("included schedule update created a second runtime")
	}
	updated, active := runtime.currentConfig()
	if !active || updated.scriptPath != filepath.Join(apiDir, "job-v2.js") || updated.trigger.Value != "0 0 2 1 *" {
		t.Fatalf("updated schedule = %#v, active=%t", updated, active)
	}
	if got := currentAPISnapshot().Schedules["sub/job"].scriptPath; got != updated.scriptPath {
		t.Fatalf("snapshot schedule path = %q, want %q", got, updated.scriptPath)
	}

	writeTestFile(t, rootPath, `{}`)
	observed, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("schedule mount removal reload: reloaded=%t err=%v", reloaded, err)
	}
	waitForSignal(t, runtime.done, "included schedule stop")
	if _, exists := currentAPISnapshot().Schedules["sub/job"]; exists {
		t.Fatal("removed included schedule remains in snapshot")
	}
	if len(observed) != 1 {
		t.Fatalf("watched file count after mount removal = %d, want 1", len(observed))
	}
}

func TestIncludedWSClientHotReloadReconnectsAndStopsWithMount(t *testing.T) {
	firstURL, firstConnected, firstDisconnected := newWebSocketRuntimeTestServer(t)
	secondURL, secondConnected, secondDisconnected := newWebSocketRuntimeTestServer(t)
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, fmt.Sprintf(`{"client":{"type":"ws_client","script":"client-v1.js","connectURL":%q}}`, firstURL))

	initial := loadTestAPIConfig(t, rootPath)
	oldSnapshot := currentAPISnapshot()
	oldBackgroundRuntimes := backgroundRuntimes
	manager := newBackgroundRuntimeManager()
	setAPISnapshot(initial.Snapshot)
	backgroundRuntimes = manager
	manager.reconcile(initial.Snapshot.Schedules, initial.Snapshot.WSClients)
	t.Cleanup(func() {
		manager.reconcile(nil, nil)
		backgroundRuntimes = oldBackgroundRuntimes
		setAPISnapshot(oldSnapshot)
	})
	waitForSignal(t, firstConnected, "included WebSocket connection")

	manager.mu.Lock()
	runtime := manager.wsClients["sub/client"]
	manager.mu.Unlock()
	if runtime == nil {
		t.Fatal("included ws_client was not started with its full name")
	}

	writeTestFile(t, childPath, fmt.Sprintf(`{"client":{"type":"ws_client","script":"client-v2.js","connectURL":%q}}`, secondURL))
	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("ws_client update reload: reloaded=%t err=%v", reloaded, err)
	}
	waitForSignal(t, firstDisconnected, "old included WebSocket disconnection")
	waitForSignal(t, secondConnected, "updated included WebSocket connection")
	updated, active := runtime.currentConfig()
	if !active || updated.connectURL != secondURL || updated.scriptPath != filepath.Join(apiDir, "client-v2.js") {
		t.Fatalf("updated ws_client = %#v, active=%t", updated, active)
	}
	if got := currentAPISnapshot().WSClients["sub/client"].connectURL; got != secondURL {
		t.Fatalf("snapshot ws_client URL = %q, want %q", got, secondURL)
	}

	writeTestFile(t, rootPath, `{}`)
	_, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("ws_client mount removal reload: reloaded=%t err=%v", reloaded, err)
	}
	waitForSignal(t, secondDisconnected, "included WebSocket mount removal")
	waitForSignal(t, runtime.done, "included ws_client stop")
	if _, exists := currentAPISnapshot().WSClients["sub/client"]; exists {
		t.Fatal("removed included ws_client remains in snapshot")
	}
}

func TestIncludedPublicAPIHotReloadUsesNewCompletePath(t *testing.T) {
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"assets":{"type":"public","path":"public-v1"}}`)

	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, childPath, `{"static":{"type":"public","path":"public-v2"}}`)

	_, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("public update reload: reloaded=%t err=%v", reloaded, err)
	}
	snapshot := currentAPISnapshot()
	if _, _, _, ok := findPublicAPIForPathInSnapshot(snapshot, "/sub/assets/app.js"); ok {
		t.Fatal("removed included public path still matches")
	}
	apiName, requestedPath, config, ok := findPublicAPIForPathInSnapshot(snapshot, "/sub/static/app.js")
	if !ok || apiName != "sub/static" || requestedPath != "app.js" {
		t.Fatalf("new public match = name %q path %q ok=%t", apiName, requestedPath, ok)
	}
	if config.Path != filepath.Join(apiDir, "public-v2") {
		t.Fatalf("new public filesystem path = %q", config.Path)
	}
	if _, exists := snapshot.APIs["sub/static"]; exists {
		t.Fatal("public definition was included in HTTP API list")
	}
}

func TestBackgroundRuntimeManagerUpdatesAndStopsSchedule(t *testing.T) {
	manager := newBackgroundRuntimeManager()
	firstSchedule, err := parseCronSchedule("0 0 1 1 *")
	if err != nil {
		t.Fatal(err)
	}
	first := scheduleJobConfig{
		name:       "job",
		scriptPath: "/tmp/job-v1.js",
		trigger:    TriggerConfig{Type: "cron", Value: "0 0 1 1 *"},
		schedule:   firstSchedule,
	}
	manager.reconcile(map[string]scheduleJobConfig{"job": first}, nil)

	manager.mu.Lock()
	runtime := manager.schedules["job"]
	manager.mu.Unlock()
	if runtime == nil {
		t.Fatal("schedule runtime was not started")
	}

	secondSchedule, err := parseCronSchedule("0 0 2 1 *")
	if err != nil {
		t.Fatal(err)
	}
	second := scheduleJobConfig{
		name:       "job",
		scriptPath: "/tmp/job-v2.js",
		trigger:    TriggerConfig{Type: "cron", Value: "0 0 2 1 *"},
		schedule:   secondSchedule,
	}
	manager.reconcile(map[string]scheduleJobConfig{"job": second}, nil)

	manager.mu.Lock()
	updatedRuntime := manager.schedules["job"]
	manager.mu.Unlock()
	if updatedRuntime != runtime {
		t.Fatal("schedule update created a second runtime")
	}
	got, active := runtime.currentConfig()
	if !active || got.scriptPath != second.scriptPath || got.trigger != second.trigger {
		t.Fatalf("schedule runtime config = %#v, want %#v", got, second)
	}

	manager.reconcile(nil, nil)
	waitForSignal(t, runtime.done, "schedule runtime stop")
	waitForCondition(t, "schedule runtime cleanup", func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		_, exists := manager.schedules["job"]
		return !exists
	})
}

func TestBackgroundRuntimeManagerUpdatesWebSocketClient(t *testing.T) {
	firstURL, firstConnected, firstDisconnected := newWebSocketRuntimeTestServer(t)
	secondURL, secondConnected, secondDisconnected := newWebSocketRuntimeTestServer(t)
	manager := newBackgroundRuntimeManager()
	first := wsClientConfig{
		name:        "client",
		scriptPath:  "/tmp/client-v1.js",
		connectURL:  firstURL,
		description: "first",
	}
	manager.reconcile(nil, map[string]wsClientConfig{"client": first})
	waitForSignal(t, firstConnected, "first WebSocket connection")

	manager.mu.Lock()
	runtime := manager.wsClients["client"]
	manager.mu.Unlock()
	if runtime == nil {
		t.Fatal("ws_client runtime was not started")
	}

	softUpdate := first
	softUpdate.scriptPath = "/tmp/client-v2.js"
	softUpdate.description = "second"
	manager.reconcile(nil, map[string]wsClientConfig{"client": softUpdate})
	select {
	case <-firstDisconnected:
		t.Fatal("script/description update unexpectedly closed the WebSocket connection")
	case <-time.After(100 * time.Millisecond):
	}

	manager.mu.Lock()
	updatedRuntime := manager.wsClients["client"]
	manager.mu.Unlock()
	if updatedRuntime != runtime {
		t.Fatal("ws_client update created a second runtime")
	}
	got, active := runtime.currentConfig()
	if !active || got.scriptPath != softUpdate.scriptPath || got.description != softUpdate.description {
		t.Fatalf("ws_client runtime config = %#v, want %#v", got, softUpdate)
	}

	reconnectUpdate := softUpdate
	reconnectUpdate.connectURL = secondURL
	manager.reconcile(nil, map[string]wsClientConfig{"client": reconnectUpdate})
	waitForSignal(t, firstDisconnected, "old WebSocket disconnection")
	waitForSignal(t, secondConnected, "new WebSocket connection")

	manager.reconcile(nil, nil)
	waitForSignal(t, secondDisconnected, "new WebSocket disconnection")
	waitForSignal(t, runtime.done, "ws_client runtime stop")
	waitForCondition(t, "ws_client runtime cleanup", func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		_, exists := manager.wsClients["client"]
		return !exists
	})
}

func TestSQLFilesConcurrentReadAndReplace(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{"api": {Description: "initial"}})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				files := currentSQLFiles()
				_ = files["api"].Description
			}
		}()
	}
	for i := 0; i < 1000; i++ {
		setSQLFiles(map[string]APIConfig{"api": {Description: fmt.Sprintf("updated-%d", i)}})
	}
	wg.Wait()
}

func TestNewAPIConfigSnapshotClonesAndIndexesDefinitions(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "api.json")
	sourceHash := [32]byte{1, 2, 3}
	files := map[string]APIConfig{
		"api": {
			SQL:         []string{"/sql/original.sql"},
			Description: "original",
		},
		"job": {
			Type:        apiTypeSchedule,
			Description: "scheduled",
		},
	}

	snapshot := newAPIConfigSnapshot(files, sourcePath, sourceHash)
	originalAPI := files["api"]
	originalAPI.SQL[0] = "/sql/mutated.sql"
	files["api"] = APIConfig{Description: "replaced"}
	originalJob := files["job"]
	originalJob.Description = "changed"
	files["job"] = originalJob

	if got := snapshot.Definitions["api"].Description; got != "original" {
		t.Fatalf("snapshot API description = %q, want original", got)
	}
	if got := snapshot.Definitions["api"].SQL[0]; got != "/sql/original.sql" {
		t.Fatalf("snapshot SQL path = %q, want original path", got)
	}
	if _, exists := snapshot.APIs["job"]; exists {
		t.Fatal("schedule definition was included in HTTP API index")
	}
	if got := snapshot.Sources["api"]; got != sourcePath {
		t.Fatalf("snapshot source = %q, want %q", got, sourcePath)
	}
	if got := snapshot.Files[sourcePath]; got.Path != sourcePath || !got.Exists || got.Hash != sourceHash {
		t.Fatalf("snapshot file state = %#v, want root file state", got)
	}
}

func TestPublishedAPISnapshotRemainsStableAfterReplacement(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{"old": {Description: "old generation"}})
	captured := currentAPISnapshot()

	setSQLFiles(map[string]APIConfig{"new": {Description: "new generation"}})

	if _, exists := captured.Definitions["old"]; !exists {
		t.Fatal("captured snapshot lost its original definition")
	}
	if _, exists := captured.Definitions["new"]; exists {
		t.Fatal("captured snapshot observed a later definition")
	}
	if _, exists := currentAPISnapshot().Definitions["new"]; !exists {
		t.Fatal("current snapshot was not replaced")
	}
}

func TestRunScriptKeepsSnapshotForNyanCallMe(t *testing.T) {
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	testDB.SetMaxOpenConns(2)

	oldTarget := writeTestScript(t, `JSON.stringify({"generation":"old"})`)
	newTarget := writeTestScript(t, `JSON.stringify({"generation":"new"})`)
	caller := writeTestScript(t, `JSON.stringify(nyanCallMe({api:"target"}))`)
	captured := newAPIConfigSnapshot(map[string]APIConfig{
		"target": {Script: oldTarget},
	}, "", [32]byte{})
	setTestSQLFiles(t, map[string]APIConfig{
		"target": {Script: newTarget},
	})

	result, err := runScriptWithSnapshot(captured, []string{caller}, map[string]interface{}{})
	if err != nil {
		t.Fatalf("runScriptWithSnapshot() error = %v", err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal([]byte(result), &decoded); err != nil {
		t.Fatalf("runScriptWithSnapshot() result = %q: %v", result, err)
	}
	if got := decoded["generation"]; got != "old" {
		t.Fatalf("nested API generation = %v, want old", got)
	}
}

func TestIncludedCompleteAPINameIsPreservedForNyanCallMeAndPush(t *testing.T) {
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	testDB.SetMaxOpenConns(2)
	apiDir := t.TempDir()
	rootPath := filepath.Join(apiDir, "api.json")
	childPath := filepath.Join(apiDir, "child.json")
	targetScript := filepath.Join(apiDir, "target.js")
	callerScript := filepath.Join(apiDir, "caller.js")
	writeTestFile(t, targetScript, `JSON.stringify({called:nyanAllParams.api})`)
	writeTestFile(t, callerScript, `JSON.stringify(nyanCallMe({api:"sub/target"}))`)
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
	writeTestFile(t, childPath, `{"target":{"script":"target.js"},"emitter":{"script":"target.js","push":"sub/target"}}`)

	loaded := loadTestAPIConfig(t, rootPath)
	if got := loaded.Snapshot.Definitions["sub/emitter"].Push; got != "sub/target" {
		t.Fatalf("included push target = %q, want complete API name", got)
	}
	result, err := runScriptWithSnapshot(loaded.Snapshot, []string{callerScript}, map[string]interface{}{})
	if err != nil {
		t.Fatalf("runScriptWithSnapshot() error = %v", err)
	}
	if result != `{"called":"sub/target"}` {
		t.Fatalf("nyanCallMe result = %q", result)
	}
}

func TestFindPublicAPIForPath(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{
		"public":        {Type: apiTypePublic, Path: "./public"},
		"public/assets": {Type: apiTypePublic, Path: "./assets"},
		"api":           {SQL: []string{"./sql/list.sql"}},
	})

	apiKey, requestedPath, _, ok := findPublicAPIForPath("/public/assets/app.js")
	if !ok {
		t.Fatal("findPublicAPIForPath() ok = false, want true")
	}
	if apiKey != "public/assets" {
		t.Fatalf("apiKey = %q, want %q", apiKey, "public/assets")
	}
	if requestedPath != "app.js" {
		t.Fatalf("requestedPath = %q, want %q", requestedPath, "app.js")
	}
}

func TestUnifiedHandlerServesPublicFileWithoutBasicAuth(t *testing.T) {
	resetJavascriptInclude(t)
	publicDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(publicDir, "test.txt"), []byte("hello public"), 0o644); err != nil {
		t.Fatal(err)
	}
	setTestSQLFiles(t, map[string]APIConfig{
		"assets": {Type: apiTypePublic, Path: publicDir},
	})

	req := httptest.NewRequest(http.MethodGet, "/assets/test.txt", nil)
	rec := httptest.NewRecorder()
	unifiedHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%q", rec.Code, http.StatusOK, rec.Body.String())
	}
	if rec.Body.String() != "hello public" {
		t.Fatalf("body = %q, want %q", rec.Body.String(), "hello public")
	}
}

func TestFileHelpersAndPublicBinaryWithoutHTTPSettings(t *testing.T) {
	dir := t.TempDir()
	apiPath := filepath.Join(dir, "api.json")
	writeTestFile(t, apiPath, `{"assets":{"type":"public","path":"./files"}}`)
	loaded := loadTestAPIConfig(t, apiPath)
	setTestAPISnapshot(t, loaded.Snapshot)
	binary := []byte{0, 255, 128, 1, 13, 10, 0, 254}
	vm := goja.New()
	registerNyanFuncs(vm, loaded.Snapshot, map[string]interface{}{"data": base64.StdEncoding.EncodeToString(binary)}, nil)
	value, err := vm.RunString(`
nyanSaveFile(nyanAllParams.data, "./files/download.bin");
nyanSaveFile(nyanBase64Encode("file helpers work"), "./files/note.txt");
nyanGetFile("./files/note.txt");`)
	if err != nil || value.String() != "file helpers work" {
		t.Fatalf("file helpers failed: value=%v err=%v", value, err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "files", "download.bin"))
	if err != nil || !bytes.Equal(saved, binary) {
		t.Fatalf("saved binary=%v err=%v", saved, err)
	}
	rec := httptest.NewRecorder()
	unifiedHandler(rec, httptest.NewRequest(http.MethodGet, "/assets/download.bin", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), binary) {
		t.Fatalf("public binary response: status=%d body=%v", rec.Code, rec.Body.Bytes())
	}
}

func TestPublicEndpointCheckOnlyWithoutParamCheck(t *testing.T) {
	resetJavascriptInclude(t)
	publicDir := t.TempDir()
	writeTestFile(t, filepath.Join(publicDir, "test.txt"), "file content")
	marker := filepath.Join(t.TempDir(), "out-ran")
	setTestSQLFiles(t, map[string]APIConfig{
		"assets": {Type: apiTypePublic, Path: publicDir, OutCheck: writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q); ({success:true,status:200});`, marker))},
	})
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, file := range []string{"test.txt", "missing.txt"} {
			t.Run(method+"/"+file, func(t *testing.T) {
				req := httptest.NewRequest(method, "/assets/"+file+"?nyan_mode=checkOnly", nil)
				rec := httptest.NewRecorder()
				unifiedHandler(rec, req)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status = %d, want 404; body=%q", rec.Code, rec.Body.String())
				}
				if rec.Header().Get("Content-Type") != "application/json" {
					t.Fatalf("content type = %q", rec.Header().Get("Content-Type"))
				}
				if method == http.MethodGet {
					var response JSONErrorResponse
					if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					if response.Success || response.Status != 404 || response.Error.Message != "No check script for this API" {
						t.Fatalf("unexpected response: %s", rec.Body.String())
					}
				}
				if strings.Contains(rec.Body.String(), "file content") {
					t.Fatal("checkOnly served the public file")
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("outCheck must not run: %v", err)
				}
			})
		}
	}
}

func TestExecutionModeAcrossTransports(t *testing.T) {
	for _, route := range []string{"http", "root", "public", "jsonrpc", "internal", "websocket", "ws_connect", "mcp_http", "mcp_stdio"} {
		for _, test := range []struct {
			name, mode string
			invalid    bool
		}{
			{name: "omitted"},
			{name: "empty", mode: `""`},
			{name: "check_only", mode: `"checkOnly"`},
			{name: "typo", mode: `"checkOnyl"`, invalid: true},
			{name: "unknown", mode: `"normal"`, invalid: true},
			{name: "case", mode: `"CHECKONLY"`, invalid: true},
			{name: "whitespace", mode: `" checkOnly "`, invalid: true},
			{name: "array", mode: `["checkOnly"]`, invalid: true},
			{name: "null", mode: `null`, invalid: true},
			{name: "number", mode: `1`, invalid: true},
			{name: "boolean", mode: `true`, invalid: true},
			{name: "object", mode: `{}`, invalid: true},
		} {
			t.Run(route+"/"+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				oldHub := hub
				hub = NewHub()
				t.Cleanup(func() { hub = oldHub })
				dir := t.TempDir()
				marker := filepath.Join(dir, "stages")
				mark := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode((nyanGetFile(%q)||"")+%q),%q);`, marker, stage+",", marker)
				}
				const allow = `({success:true,status:200});`
				definition := APIConfig{ParamCheck: writeTestScript(t, mark("input")+allow), Script: writeTestScript(t, mark("body")+allow), OutCheck: writeTestScript(t, mark("out")+allow), Push: "events"}
				if route == "public" {
					definition.Type, definition.Path = apiTypePublic, dir
					writeTestFile(t, filepath.Join(dir, "file.txt"), "file content")
				}
				setTestSQLFiles(t, map[string]APIConfig{"tool": definition, "events": {Script: writeTestScript(t, mark("push")+allow)}})
				params := map[string]interface{}{"api": "tool"}
				query := url.Values{"api": {"tool"}}
				if test.mode != "" {
					var mode interface{}
					if err := json.Unmarshal([]byte(test.mode), &mode); err != nil {
						t.Fatal(err)
					}
					params["nyan_mode"] = mode
					value, ok := mode.(string)
					if !ok {
						value = test.mode
					}
					query.Set("nyan_mode", value)
				}
				encoded, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				snapshot := currentAPISnapshot()
				wantStatus := http.StatusOK
				if test.invalid {
					wantStatus = http.StatusBadRequest
				}
				switch route {
				case "http", "root", "public", "jsonrpc", "ws_connect":
					path := "/tool"
					if route == "root" {
						path = "/"
					} else if route == "public" {
						path = "/tool/file.txt"
					}
					req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded))
					req.Header.Set("Content-Type", "application/json")
					if route == "public" || route == "ws_connect" {
						req = httptest.NewRequest(http.MethodGet, path+"?"+query.Encode(), nil)
					} else if route == "jsonrpc" {
						req = httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tool","params":`+string(encoded)+`}`))
					}
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					rec := httptest.NewRecorder()
					if route == "jsonrpc" {
						handleJSONRPCWithSnapshot(snapshot, rec, req)
					} else if route == "ws_connect" {
						allowed := checkWebSocketConnection(snapshot, rec, req)
						if allowed != (!test.invalid && test.name != "check_only") {
							t.Fatalf("connection allowed=%v", allowed)
						}
					} else {
						unifiedHandler(rec, req)
					}
					if rec.Code != wantStatus {
						t.Fatalf("status=%d want=%d body=%s", rec.Code, wantStatus, rec.Body.String())
					}
				case "internal":
					vm := goja.New()
					registerNyanFuncs(vm, snapshot, map[string]interface{}{}, nil)
					_, err := vm.RunString(`nyanCallMe(` + string(encoded) + `);`)
					if (err != nil) != test.invalid {
						t.Fatalf("JavaScript error=%v, want error=%v", err, test.invalid)
					}
				case "websocket":
					req := httptest.NewRequest(http.MethodGet, "/tool", nil)
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					response := decodeTestJSONObject(t, executeWebSocketAPIMessage(req, encoded))
					if response["status"] != float64(wantStatus) {
						t.Fatalf("WebSocket response=%#v", response)
					}
				case "mcp_http", "mcp_stdio":
					server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "tool"}}}
					message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":` + string(encoded) + `}}`
					var response map[string]interface{}
					if route == "mcp_stdio" {
						server.Transport = "stdio"
						state := mcpStdioReady
						response, _ = handleMCPStdioMessage(snapshot, "test_mcp", server, &state, []byte(message))
					} else {
						rec := performTestMCPRequest(t, snapshot, server, message, "")
						if rec.Code != http.StatusOK {
							t.Fatalf("MCP HTTP status=%d", rec.Code)
						}
						response = decodeTestJSONObject(t, rec.Body.Bytes())
					}
					result, ok := response["result"].(map[string]interface{})
					if !ok || (result["isError"] == true) != test.invalid {
						t.Fatalf("MCP response=%#v", response)
					}
				}
				wantStages := "input,body,out,push,"
				if test.invalid {
					wantStages = ""
				} else if test.name == "check_only" || route == "ws_connect" {
					wantStages = "input,"
				} else if route == "public" {
					wantStages = "input,out,"
				}
				stages, err := os.ReadFile(marker)
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if string(stages) != wantStages {
					t.Fatalf("stages=%q want=%q", stages, wantStages)
				}
			})
		}
	}
}

func TestExecutionModeDuplicateValuesAndBodyPrecedence(t *testing.T) {
	for _, test := range []struct {
		name, query, body, contentType string
		status                         int
	}{
		{name: "duplicate_query", query: "nyan_mode=checkOnly&nyan_mode=checkOnly", status: 400},
		{name: "duplicate_form", body: "nyan_mode=checkOnly&nyan_mode=checkOnly", contentType: "application/x-www-form-urlencoded", status: 400},
		{name: "comma_query", query: "nyan_mode=checkOnly,checkOnly", status: 400},
		{name: "form_overrides_query", query: "nyan_mode=unknown", body: "nyan_mode=checkOnly", contentType: "application/x-www-form-urlencoded", status: 200},
		{name: "json_overrides_query", query: "nyan_mode=checkOnly&nyan_mode=checkOnly", body: `{"nyan_mode":"checkOnly"}`, contentType: "application/json", status: 200},
		{name: "invalid_body_overrides_query", query: "nyan_mode=checkOnly", body: `{"nyan_mode":null}`, contentType: "application/json", status: 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			marker := filepath.Join(t.TempDir(), "input")
			setTestSQLFiles(t, map[string]APIConfig{"tool": {
				ParamCheck: writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q); ({success:true,status:200});`, marker)),
				Script:     writeTestScript(t, `throw new Error("body must not run");`),
			}})
			req := httptest.NewRequest(http.MethodPost, "/tool?"+test.query, strings.NewReader(test.body))
			req.Header.Set("Content-Type", test.contentType)
			rec := httptest.NewRecorder()
			handleRequest(rec, req)
			if rec.Code != test.status {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, test.status, rec.Body.String())
			}
			_, err := os.Stat(marker)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if (err == nil) != (test.status == 200) {
				t.Fatalf("input check ran=%v", err == nil)
			}
		})
	}
}

func TestCheckStatusIsRequiredAndValid(t *testing.T) {
	resetJavascriptInclude(t)
	for _, field := range []string{"", `,"status":null`, `,"status":0`, `,"status":-1`, `,"status":99`, `,"status":100`, `,"status":199`, `,"status":600`, `,"status":999`, `,"status":1000`, `,"status":200.5`, `,"status":"200"`, `,"status":true`, `,"status":[]`, `,"status":{}`, `,"status":1e100`, `,"status":200`, `,"status":201`, `,"status":503`, `,"status":599`} {
		for _, success := range []bool{true, false} {
			t.Run(fmt.Sprintf("%t/%s", success, field), func(t *testing.T) {
				body := fmt.Sprintf(`{"success":%t%s,"result":"kept","error":"detail"}`, success, field)
				path := writeTestScript(t, fmt.Sprintf(`%q;`, body))
				gotSuccess, status, detail, gotBody, err := runCheckScriptWithSnapshot(nil, path, map[string]interface{}{}, nil)
				valid := field == `,"status":200` || field == `,"status":201` || field == `,"status":503` || field == `,"status":599`
				if !valid {
					if err == nil || status != http.StatusInternalServerError || gotSuccess {
						t.Fatalf("invalid status accepted: success=%v status=%d err=%v", gotSuccess, status, err)
					}
					return
				}
				want := decodeTestJSONObject(t, []byte(body))
				if err != nil || gotSuccess != success || status != int(want["status"].(float64)) || gotBody != body || detail != "detail" {
					t.Fatalf("valid check changed: success=%v status=%d body=%s detail=%v err=%v", gotSuccess, status, gotBody, detail, err)
				}
			})
		}
	}
}

func TestCheckSuccessIsRequiredAndBoolean(t *testing.T) {
	resetJavascriptInclude(t)
	for _, field := range []string{"", `,"success":null`, `,"success":"true"`, `,"success":"false"`, `,"success":0`, `,"success":1`, `,"success":[]`, `,"success":{}`, `,"success":true`, `,"success":false`} {
		for _, format := range []string{"object", "json_string"} {
			t.Run(format+"/"+field, func(t *testing.T) {
				body := `{"status":200,"result":"kept","error":"detail"` + field + `}`
				script := "(" + body + ");"
				if format == "json_string" {
					script = fmt.Sprintf(`%q;`, body)
				}
				success, status, detail, gotBody, err := runCheckScriptWithSnapshot(nil, writeTestScript(t, script), map[string]interface{}{}, nil)
				valid := field == `,"success":true` || field == `,"success":false`
				if !valid {
					if err == nil || status != http.StatusInternalServerError || success {
						t.Fatalf("invalid success accepted: success=%v status=%d err=%v", success, status, err)
					}
					return
				}
				if err != nil || success != (field == `,"success":true`) || status != 200 || detail != "detail" || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(gotBody)), decodeTestJSONObject(t, []byte(body))) {
					t.Fatalf("valid check changed: success=%v status=%d body=%s detail=%v err=%v", success, status, gotBody, detail, err)
				}
			})
		}
	}
}

func TestInvalidCheckResultStopsExecutionAcrossTransports(t *testing.T) {
	for _, route := range []string{"http", "root", "public", "jsonrpc", "internal", "websocket", "mcp_http", "mcp_stdio"} {
		for _, test := range []string{"param", "rejected", "checkOnly", "out", "param/missing_success", "checkOnly/missing_success", "out/missing_success", "param/null_success", "checkOnly/null_success", "out/null_success"} {
			t.Run(route+"/"+test, func(t *testing.T) {
				stage, invalidField, _ := strings.Cut(test, "/")
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				dir := t.TempDir()
				mark := func(name string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q);`, filepath.Join(dir, name))
				}
				const allow = `({success:true,status:200});`
				invalid := `({success:true,status:0});`
				if stage == "rejected" {
					invalid = `({success:false,status:0});`
				}
				if invalidField == "missing_success" {
					invalid = `({status:200});`
				} else if invalidField == "null_success" {
					invalid = `({success:null,status:200});`
				}
				input, output := invalid, allow
				if stage == "out" {
					input, output = allow, invalid
				}
				definition := APIConfig{ParamCheck: writeTestScript(t, mark("param")+input), Script: writeTestScript(t, mark("body")+allow), OutCheck: writeTestScript(t, mark("out")+output), Push: "events"}
				if route == "public" {
					definition.Type, definition.Path = apiTypePublic, dir
					writeTestFile(t, filepath.Join(dir, "file.txt"), "file must not be sent")
				}
				setTestSQLFiles(t, map[string]APIConfig{
					"tool":   definition,
					"events": {ParamCheck: writeTestScript(t, mark("push_param")+allow), Script: writeTestScript(t, mark("push_body")+allow), OutCheck: writeTestScript(t, mark("push_out")+allow)},
				})
				params := map[string]interface{}{"api": "tool"}
				if stage == "checkOnly" {
					params["nyan_mode"] = "checkOnly"
				}
				encodedParams, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				snapshot := currentAPISnapshot()
				switch route {
				case "http", "root", "public", "jsonrpc":
					path := "/tool"
					if route == "root" {
						path = "/"
					} else if route == "public" {
						path = "/tool/file.txt"
					}
					body := string(encodedParams)
					if route == "jsonrpc" {
						path, body = "/nyan-rpc", `{"jsonrpc":"2.0","id":1,"method":"tool","params":`+body+`}`
					}
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					if route == "public" {
						if stage == "checkOnly" {
							path += "?nyan_mode=checkOnly"
						}
						req = httptest.NewRequest(http.MethodGet, path, nil)
					}
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					rec := httptest.NewRecorder()
					if route == "jsonrpc" {
						handleJSONRPCWithSnapshot(snapshot, rec, req)
					} else {
						unifiedHandler(rec, req)
					}
					if rec.Code != http.StatusInternalServerError || !json.Valid(rec.Body.Bytes()) {
						t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
					}
				case "internal":
					vm := goja.New()
					registerNyanFuncs(vm, snapshot, map[string]interface{}{}, nil)
					if _, err := vm.RunString(`nyanCallMe(` + string(encodedParams) + `);`); err == nil {
						t.Fatal("invalid check result did not raise a JavaScript exception")
					}
				case "websocket":
					req := httptest.NewRequest(http.MethodGet, "/tool", nil)
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					response := decodeTestJSONObject(t, executeWebSocketAPIMessage(req, encodedParams))
					if response["status"] != float64(500) {
						t.Fatalf("WebSocket response=%#v", response)
					}
				case "mcp_http", "mcp_stdio":
					server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "tool"}}}
					message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":` + string(encodedParams) + `}}`
					var response map[string]interface{}
					if route == "mcp_stdio" {
						server.Transport = "stdio"
						state := mcpStdioReady
						response, _ = handleMCPStdioMessage(snapshot, "test_mcp", server, &state, []byte(message))
					} else {
						rec := performTestMCPRequest(t, snapshot, server, message, "")
						if rec.Code != http.StatusOK {
							t.Fatalf("MCP HTTP status=%d", rec.Code)
						}
						response = decodeTestJSONObject(t, rec.Body.Bytes())
					}
					result, ok := response["result"].(map[string]interface{})
					if !ok || result["isError"] != true {
						t.Fatalf("MCP response=%#v", response)
					}
				}
				for _, name := range []string{"param", "body", "out", "push_param", "push_body", "push_out"} {
					_, err := os.Stat(filepath.Join(dir, name))
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					want := name == "param" || stage == "out" && (name == "out" || name == "body" && route != "public")
					if (err == nil) != want {
						t.Errorf("%s executed=%v, want %v", name, err == nil, want)
					}
				}
			})
		}
	}
}

func TestPublicParamCheckUsesSuccess(t *testing.T) {
	for _, test := range []struct {
		name, check                 string
		status                      int
		outStatus                   int
		checkOnly, legacy, wantFile bool
	}{
		{name: "unset", status: 200, wantFile: true},
		{name: "success_200", check: `({success:true,status:200});`, status: 200, wantFile: true},
		{name: "success_201", check: `({success:true,status:201});`, status: 200, wantFile: true},
		{name: "success_503", check: `({success:true,status:503});`, status: 200, wantFile: true},
		{name: "success_without_status", check: `({success:true});`, status: 500},
		{name: "legacy_check", check: `({success:true,status:201});`, status: 200, legacy: true, wantFile: true},
		{name: "output_preserves_status", check: `({success:true,status:503});`, status: 200, outStatus: 201, wantFile: true},
		{name: "denied", check: `({success:false,status:403,result:"denied"});`, status: 403},
		{name: "denied_with_200", check: `({success:false,status:200,result:"denied"});`, status: 200},
		{name: "exception", check: `throw new Error("input failed");`, status: 500},
		{name: "check_only", check: `({success:true,status:201,result:"checked"});`, status: 201, checkOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "test.txt"), "original file")
			marker := filepath.Join(t.TempDir(), "out")
			outStatus := test.outStatus
			if outStatus == 0 {
				outStatus = 200
			}
			definition := APIConfig{Type: apiTypePublic, Path: dir, OutCheck: writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q); ({success:true,status:%d});`, marker, outStatus))}
			if test.check != "" {
				definition.ParamCheck = writeTestScript(t, test.check)
				if test.legacy {
					definition.Check, definition.ParamCheck = definition.ParamCheck, ""
				}
			}
			setTestSQLFiles(t, map[string]APIConfig{"assets": definition})
			path := "/assets/test.txt"
			if test.checkOnly {
				path += "?nyan_mode=checkOnly"
			}
			w := httptest.NewRecorder()
			unifiedHandler(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != test.status || (w.Body.String() == "original file") != test.wantFile {
				t.Fatalf("HTTP %d body=%s, want status=%d file=%t", w.Code, w.Body.String(), test.status, test.wantFile)
			}
			data, err := os.ReadFile(marker)
			if test.wantFile {
				if err != nil || string(data) != "ran" {
					t.Fatalf("outCheck did not run: %q %v", data, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("outCheck ran after input check stopped request: %q %v", data, err)
			}
		})
	}
}

func TestPublicEndpointOutCheckBlocksFile(t *testing.T) {
	resetJavascriptInclude(t)
	publicDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(publicDir, "test.txt"), []byte("unexpected"), 0o644); err != nil {
		t.Fatal(err)
	}
	outCheckScript := writeTestScript(t, `
({ success: false, status: 409, result: { message: "blocked", body: nyanAllParams.nyan_output_body } });
`)
	setTestSQLFiles(t, map[string]APIConfig{
		"assets": {Type: apiTypePublic, Path: publicDir, OutCheck: outCheckScript},
	})

	req := httptest.NewRequest(http.MethodGet, "/assets/test.txt", nil)
	rec := httptest.NewRecorder()
	unifiedHandler(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d; body=%q", rec.Code, http.StatusConflict, rec.Body.String())
	}
	if rec.Body.String() == "unexpected" {
		t.Fatal("outCheck failure returned original file content")
	}
}

func TestPublicEndpointOutCheckPreservesStatus(t *testing.T) {
	for _, status := range []int{200, 201, 204, 205, 304, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			resetJavascriptInclude(t)
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "test.txt"), "original file")
			setTestSQLFiles(t, map[string]APIConfig{
				"assets": {Type: apiTypePublic, Path: dir, OutCheck: writeTestScript(t, fmt.Sprintf(`({success:true,status:%d,result:"must not replace file"});`, status))},
			})
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				r := httptest.NewRequest(method, "/assets/test.txt", nil)
				w := httptest.NewRecorder()
				unifiedHandler(w, r)
				wantBody := "original file"
				if method == http.MethodHead {
					wantBody = ""
				}
				if w.Code != http.StatusOK || w.Body.String() != wantBody {
					t.Fatalf("successful outCheck replaced file: %s HTTP %d %s", method, w.Code, w.Body.String())
				}
			}
		})
	}
}

func TestRunOutCheckScriptAllowsOutput(t *testing.T) {
	resetJavascriptInclude(t)
	scriptPath := writeTestScript(t, `
if (nyanAllParams.nyan_output.body === "main ok" && nyanAllParams.nyan_output_body === "main ok") {
  ({ success: true, status: 200, result: {} });
} else {
  ({ success: false, status: 409, result: { body: nyanAllParams.nyan_output_body } });
}
`)

	handled, statusCode, jsonStr, err := runOutCheckScript(APIConfig{OutCheck: scriptPath}, map[string]interface{}{}, 201, "application/json", []byte("main ok"))
	if err != nil {
		t.Fatalf("runOutCheckScript() error = %v", err)
	}
	if handled {
		t.Fatalf("handled = true, want false; status=%d body=%q", statusCode, jsonStr)
	}
	if statusCode != http.StatusCreated {
		t.Fatalf("status=%d, want original status 201", statusCode)
	}
}

func TestRunOutCheckScriptBlocksOutput(t *testing.T) {
	resetJavascriptInclude(t)
	scriptPath := writeTestScript(t, `
({ success: false, status: 409, result: { message: "output mismatch", body: nyanAllParams.nyan_output_body } });
`)

	handled, statusCode, jsonStr, err := runOutCheckScript(APIConfig{OutCheck: scriptPath}, map[string]interface{}{}, 200, "application/json", []byte("unexpected"))
	if err != nil {
		t.Fatalf("runOutCheckScript() error = %v", err)
	}
	if !handled {
		t.Fatal("handled = false, want true")
	}
	if statusCode != 409 {
		t.Fatalf("statusCode = %d, want 409", statusCode)
	}
	var response map[string]interface{}
	if err := json.Unmarshal([]byte(jsonStr), &response); err != nil {
		t.Fatalf("failed to unmarshal outCheck response %q: %v", jsonStr, err)
	}
	if response["success"] != false {
		t.Fatalf("success = %v, want false", response["success"])
	}
}

func TestCollectRequestParamsKeepsJSONObjectAsSingleValue(t *testing.T) {
	req := httptest.NewRequest("GET", "/addhogejson?doc={%22id%22:36,%20%22name%22:%22%E3%82%B5%E3%83%96%E3%83%AD%E3%83%BC%22}", nil)

	params, err := collectRequestParams(req)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]interface{}{"id": float64(36), "name": "サブロー"}
	if !reflect.DeepEqual(params["doc"], want) {
		t.Fatalf("doc = %#v", params["doc"])
	}
}

func TestCollectRequestParamsStillSplitsCommaSeparatedValues(t *testing.T) {
	req := httptest.NewRequest("GET", "/ids?ids=1,2,3", nil)

	params, err := collectRequestParams(req)
	if err != nil {
		t.Fatal(err)
	}

	got, ok := params["ids"].([]string)
	if !ok {
		t.Fatalf("ids type = %T", params["ids"])
	}
	if strings.Join(got, ",") != "1,2,3" {
		t.Fatalf("ids = %#v", got)
	}
}

func TestCollectRequestParamsBodyOverridesQuery(t *testing.T) {
	for _, test := range []struct {
		name, contentType, query, body, want string
	}{
		{"json_merge", "application/json", "api=target&value=query&queryOnly=1", `{"value":"body","bodyOnly":2}`, `{"api":"target","value":"body","queryOnly":"1","bodyOnly":2}`},
		{"json_empty", "application/json", "api=target&nyan_mode=checkOnly", "", `{"api":"target","nyan_mode":"checkOnly"}`},
		{"json_null_body", "application/json", "api=target", "null", `{"api":"target"}`},
		{"json_explicit_values", "application/json", "a=query&b=query&c=query&d=query&e=query", `{"a":null,"b":false,"c":0,"d":"","e":[]}`, `{"a":null,"b":false,"c":0,"d":"","e":[]}`},
		{"json_preserves_types", "application/json", "tag=a&tag=b&ids=1,2&doc=%7B%22x%22%3A1%7D", `{"value":"a,b"}`, `{"tag":["a","b"],"ids":["1","2"],"doc":{"x":1},"value":"a,b"}`},
		{"form_merge", "application/x-www-form-urlencoded", "api=target&value=query&queryOnly=1&nyan_mode=checkOnly", "value=body&bodyOnly=2&nyan_mode=checkOnly", `{"api":"target","value":"body","queryOnly":"1","bodyOnly":"2","nyan_mode":"checkOnly"}`},
		{"form_single_over_multiple", "application/x-www-form-urlencoded", "tag=a&tag=b", "tag=c", `{"tag":"c"}`},
		{"form_multiple_over_single", "application/x-www-form-urlencoded", "tag=a", "tag=b&tag=c", `{"tag":["b","c"]}`},
		{"form_conversions", "application/x-www-form-urlencoded", "ids=query&doc=query", "ids=1,2&doc=%7B%22x%22%3A1%7D&empty=", `{"ids":["1","2"],"doc":{"x":1},"empty":""}`},
		{"form_empty_override", "application/x-www-form-urlencoded", "nyan_mode=checkOnly", "nyan_mode=", `{"nyan_mode":""}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/?"+test.query+"&nyan_request=forged", strings.NewReader(test.body))
			r.Header.Set("Content-Type", test.contentType)
			params, err := collectRequestParams(r)
			if err != nil {
				t.Fatal(err)
			}
			request, ok := params["nyan_request"].(map[string]interface{})
			if !ok || request["body"] != test.body || request["path"] != "/" {
				t.Fatalf("actual request context lost: %#v", params["nyan_request"])
			}
			if !reflect.DeepEqual(request["query"], urlValuesToInterfaceMap(r.URL.Query())) {
				t.Fatalf("query source changed: %#v", request["query"])
			}
			if test.contentType == "application/json" {
				var want interface{}
				if test.body != "" {
					if err := json.Unmarshal([]byte(test.body), &want); err != nil {
						t.Fatal(err)
					}
				}
				if !reflect.DeepEqual(request["json"], want) {
					t.Fatalf("JSON source changed: %#v", request["json"])
				}
			} else {
				values, err := url.ParseQuery(test.body)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(request["form"], urlValuesToInterfaceMap(values)) {
					t.Fatalf("form source changed: %#v", request["form"])
				}
			}
			delete(params, "nyan_request")
			got, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decodeTestJSONObject(t, got), decodeTestJSONObject(t, []byte(test.want))) {
				t.Fatalf("params=%s, want %s", got, test.want)
			}
		})
	}
}

func TestHTTPMergedParamsControlCheckOnly(t *testing.T) {
	for _, route := range []string{"/target?", "/?api=target&"} {
		for _, test := range []struct {
			name, contentType, body string
			checkOnly               bool
		}{
			{"json_query_mode", "application/json", `{"value":"body"}`, true},
			{"json_duplicate_mode", "application/json", `{"value":"body","nyan_mode":"checkOnly"}`, true},
			{"json_body_mode_overrides", "application/json", `{"value":"body","nyan_mode":""}`, false},
			{"form_query_mode", "application/x-www-form-urlencoded", "value=body", true},
			{"form_duplicate_mode", "application/x-www-form-urlencoded", "value=body&nyan_mode=checkOnly", true},
			{"form_body_mode_overrides", "application/x-www-form-urlencoded", "value=body&nyan_mode=", false},
		} {
			t.Run(route+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				dir := t.TempDir()
				mark := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"), %q);`, filepath.Join(dir, stage))
				}
				setTestSQLFiles(t, map[string]APIConfig{
					"target": {
						ParamCheck: writeTestScript(t, mark("param")+`
if (nyanAllParams.api !== "target" || nyanAllParams.tenant !== "abc" || nyanAllParams.value !== "body") throw new Error("wrong merged params");
if (nyanRequest.query.value !== "query" || nyanRequest.query.nyan_mode !== "checkOnly") throw new Error("query context changed");
if ((nyanRequest.json || nyanRequest.form).value !== "body") throw new Error("body context changed");
({success:true,status:200,result:{checked:true}});`),
						Script:   writeTestScript(t, mark("body")+`({success:true,status:200,result:{executed:true}});`),
						OutCheck: writeTestScript(t, mark("out")+`({success:true,status:200});`),
						Push:     "events",
					},
					"events": {Script: writeTestScript(t, mark("push")+`({status:200});`)},
				})
				r := httptest.NewRequest(http.MethodPost, route+"tenant=abc&value=query&nyan_mode=checkOnly", strings.NewReader(test.body))
				r.Header.Set("Content-Type", test.contentType)
				w := httptest.NewRecorder()
				handleRequest(w, r)
				if w.Code != 200 {
					t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
				}
				result := decodeTestJSONObject(t, w.Body.Bytes())["result"]
				key := "executed"
				if test.checkOnly {
					key = "checked"
				}
				if !reflect.DeepEqual(result, map[string]interface{}{key: true}) {
					t.Fatalf("unexpected result: %#v", result)
				}
				for _, stage := range []string{"param", "body", "out", "push"} {
					data, err := os.ReadFile(filepath.Join(dir, stage))
					if stage == "param" || !test.checkOnly {
						if err != nil || string(data) != "ran" {
							t.Fatalf("%s did not run: %q %v", stage, data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Fatalf("%s ran during checkOnly: %q %v", stage, data, err)
					}
				}
			})
		}
	}
}

func TestAPISelectionUsesPathAndRPCMethod(t *testing.T) {
	for _, test := range []struct {
		name, path, contentType, body, api string
		status                             int
		rpc, checkOnly                     bool
	}{
		{name: "query", path: "/sub/alpha?api=beta", api: "sub/alpha", status: 200},
		{name: "duplicate_query", path: "/sub/alpha?api=beta&api=beta", api: "sub/alpha", status: 200},
		{name: "json", path: "/sub/alpha?api=beta", contentType: "application/json", body: `{"api":"beta"}`, api: "sub/alpha", status: 200},
		{name: "json_null", path: "/sub/alpha", contentType: "application/json", body: `{"api":null}`, api: "sub/alpha", status: 200},
		{name: "json_array", path: "/sub/alpha", contentType: "application/json", body: `{"api":["beta"]}`, api: "sub/alpha", status: 200},
		{name: "json_empty", path: "/sub/alpha", contentType: "application/json", body: `{"api":""}`, api: "sub/alpha", status: 200},
		{name: "form", path: "/sub/alpha", contentType: "application/x-www-form-urlencoded", body: "api=beta", api: "sub/alpha", status: 200},
		{name: "missing_path", path: "/missing?api=beta", status: 404},
		{name: "root_query", path: "/?api=beta", api: "beta", status: 200},
		{name: "root_body", path: "/?api=sub/alpha", contentType: "application/json", body: `{"api":"beta"}`, api: "beta", status: 200},
		{name: "root_missing", path: "/", status: 400},
		{name: "check_only", path: "/sub/alpha?api=beta&nyan_mode=checkOnly", api: "sub/alpha", status: 200, checkOnly: true},
		{name: "denied", path: "/sub/alpha?api=beta&deny=yes", api: "sub/alpha", status: 403},
		{name: "rpc", rpc: true, body: `{"jsonrpc":"2.0","id":1,"method":"sub/alpha","params":{"api":"beta"}}`, api: "sub/alpha", status: 200},
		{name: "rpc_null", rpc: true, body: `{"jsonrpc":"2.0","id":1,"method":"sub/alpha","params":{"api":null}}`, api: "sub/alpha", status: 200},
		{name: "rpc_array", rpc: true, body: `{"jsonrpc":"2.0","id":1,"method":"sub/alpha","params":{"api":["beta"]}}`, api: "sub/alpha", status: 200},
		{name: "rpc_missing_method", rpc: true, body: `{"jsonrpc":"2.0","id":1,"method":"missing","params":{"api":"beta"}}`, status: 404},
		{name: "rpc_empty_method", rpc: true, body: `{"jsonrpc":"2.0","id":1,"method":"","params":{"api":"beta"}}`, status: 404},
		{name: "rpc_check_only", rpc: true, body: `{"jsonrpc":"2.0","id":1,"method":"sub/alpha","params":{"api":"beta","nyan_mode":"checkOnly"}}`, api: "sub/alpha", status: 200, checkOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t)
			dir := t.TempDir()
			files := make(map[string]APIConfig)
			for _, api := range []string{"sub/alpha", "beta"} {
				mark := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q);`, filepath.Join(dir, api, stage))
				}
				guard := fmt.Sprintf(`if(nyanAllParams.api!==%q) throw new Error("wrong effective API name");`, api)
				files[api] = APIConfig{
					ParamCheck: writeTestScript(t, guard+mark("param")+`({success:!nyanAllParams.deny,status:nyanAllParams.deny?403:200,result:{api:nyanAllParams.api,request:nyanRequest}});`),
					Script:     writeTestScript(t, guard+mark("body")+`({success:true,status:200,result:{api:nyanAllParams.api,request:nyanRequest}});`),
					OutCheck:   writeTestScript(t, guard+mark("out")+`({success:true,status:200});`),
					Push:       api + "/events",
				}
				files[api+"/events"] = APIConfig{Script: writeTestScript(t, mark("push")+`({status:200});`)}
			}
			setTestSQLFiles(t, files)
			path, contentType := test.path, test.contentType
			if test.rpc {
				path, contentType = "/nyan-rpc", "application/json"
			}
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(test.body))
			r.Header.Set("Content-Type", contentType)
			r.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
			w := httptest.NewRecorder()
			if test.rpc {
				handleJSONRPC(w, r)
			} else {
				unifiedHandler(w, r)
			}
			if w.Code != test.status {
				t.Fatalf("HTTP %d, want %d: %s", w.Code, test.status, w.Body.String())
			}
			if test.api != "" {
				response := decodeTestJSONObject(t, w.Body.Bytes())
				if test.rpc {
					response = response["result"].(map[string]interface{})
				}
				result := response["result"].(map[string]interface{})
				if result["api"] != test.api {
					t.Fatalf("selected API=%v, want %s", result["api"], test.api)
				}
				request := result["request"].(map[string]interface{})
				if request["path"] != path && request["path"] != strings.Split(path, "?")[0] {
					t.Fatalf("request path changed: %#v", request)
				}
				if contentType == "application/json" && !reflect.DeepEqual(request["json"], decodeTestJSONObject(t, []byte(test.body))) {
					t.Fatalf("original JSON changed: %#v", request["json"])
				}
				query, _ := json.Marshal(urlValuesToInterfaceMap(r.URL.Query()))
				if !reflect.DeepEqual(request["query"], decodeTestJSONObject(t, query)) {
					t.Fatalf("original query changed: %#v", request["query"])
				}
				if contentType == "application/x-www-form-urlencoded" && !reflect.DeepEqual(request["form"], map[string]interface{}{"api": "beta"}) {
					t.Fatalf("original form changed: %#v", request["form"])
				}
			}
			for _, api := range []string{"sub/alpha", "beta"} {
				for _, stage := range []string{"param", "body", "out", "push"} {
					data, err := os.ReadFile(filepath.Join(dir, api, stage))
					want := api == test.api && (stage == "param" || (!test.checkOnly && test.status == 200))
					if want {
						if err != nil || string(data) != "ran" {
							t.Fatalf("%s/%s did not run: %q %v", api, stage, data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Fatalf("unexpected %s/%s execution: %q %v", api, stage, data, err)
					}
				}
			}
		})
	}
}

func TestSQLReviewPlaceholderLiteralBoundaries(t *testing.T) {
	setTestSQLiteDB(t)
	for _, test := range []struct {
		name, source, wantQuery, wantResult string
	}{
		{"addition", `SELECT /*value*/1+1 AS value`, `SELECT ?+1 AS value`, `[{"value":10}]`},
		{"negative", `SELECT /*value*/-1*2 AS value`, `SELECT ?*2 AS value`, `[{"value":18}]`},
		{"exponent", `SELECT /*value*/1e-3+1 AS value`, `SELECT ?+1 AS value`, `[{"value":10}]`},
		{"leading_decimal", `SELECT /*value*/.5/3 AS value`, `SELECT ?/3 AS value`, `[{"value":3}]`},
		{"line_comment", "SELECT /*value*/1-- comment\n+1 AS value", "SELECT ?-- comment\n+1 AS value", `[{"value":10}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			query, args, err := prepareQueryWithParams(test.source, map[string]interface{}{"value": 9})
			if err != nil {
				t.Fatal(err)
			}
			if query != test.wantQuery || !reflect.DeepEqual(args, []interface{}{9}) {
				t.Fatalf("query=%q args=%#v", query, args)
			}
			body, err := queryTestRowsJSON(t, query, args...)
			if err != nil || string(body) != test.wantResult {
				t.Fatalf("body=%s err=%v, want %s", body, err, test.wantResult)
			}
		})
	}
	for _, source := range []string{`SELECT /*note*/1invalid`, `SELECT /*note*/1e+`, `SELECT /*note*/SELECT`} {
		query, args, err := prepareQueryWithParams(source, nil)
		if err != nil {
			t.Fatal(err)
		}
		if query != source || len(args) != 0 {
			t.Fatalf("nonliteral was replaced: query=%q args=%#v", query, args)
		}
	}
}

func TestSQLReviewDialectParameterBinding(t *testing.T) {
	oldType := dbType
	t.Cleanup(func() { dbType = oldType })
	for _, test := range []struct {
		name, driver, source, wantQuery string
	}{
		{"postgres_cast", "postgres", `SELECT /*value*/1::bigint AS value`, `SELECT $1::bigint AS value`},
		{"postgres_boolean_cast", "postgres", `SELECT /*value*/true::text AS value`, `SELECT $1::text AS value`},
		{"postgres_array", "postgres", `SELECT ARRAY[/*value*/1] AS value`, `SELECT ARRAY[$1] AS value`},
		{"postgres_subscript", "postgres", `SELECT values[/*value*/1] AS value`, `SELECT values[$1] AS value`},
		{"duckdb_list", "duckdb", `SELECT [/*value*/1] AS value`, `SELECT [?] AS value`},
		{"sqlite_identifier", "sqlite3", `SELECT [/*ignored*/1], /*value*/1 AS value`, `SELECT [/*ignored*/1], ? AS value`},
		{"mysql_escape", "mysql", `SELECT 'it\'s /*ignored*/1', /*value*/1 AS value`, `SELECT 'it\'s /*ignored*/1', ? AS value`},
		{"postgres_escape", "postgres", `SELECT E'it\'s /*ignored*/1', /*value*/1 AS value`, `SELECT E'it\'s /*ignored*/1', $1 AS value`},
		{"postgres_standard_string", "postgres", `SELECT '\', /*value*/1 AS value`, `SELECT '\', $1 AS value`},
		{"sqlite_default_string", "sqlite3", `SELECT /*value*/'\' AS value`, `SELECT ? AS value`},
	} {
		t.Run(test.name, func(t *testing.T) {
			dbType = test.driver
			query, args, err := prepareQueryWithParams(test.source, map[string]interface{}{"value": 9})
			if err != nil {
				t.Fatal(err)
			}
			if query != test.wantQuery || !reflect.DeepEqual(args, []interface{}{9}) {
				t.Fatalf("query=%q args=%#v, want %q with [9]", query, args, test.wantQuery)
			}
		})
	}
	for _, source := range []string{`SELECT /*value*/1+1`, `SELECT /*value*/1::bigint`} {
		schema := generateSQLInputSchemaFromSources([]string{source})
		property := schema["properties"].(map[string]interface{})["value"].(map[string]interface{})
		if property["type"] != "integer" || !reflect.DeepEqual(property["examples"], []interface{}{int64(1)}) {
			t.Fatalf("schema default includes operator or cast: %#v", property)
		}
	}
}

func TestSQLReviewBackslashLiteralPreservesConditionalParameters(t *testing.T) {
	setTestSQLiteDB(t)
	if _, err := db.Exec(`CREATE TABLE items(id INTEGER); INSERT INTO items VALUES(1),(2)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backslash.sql")
	writeTestFile(t, path, `SELECT '\' AS path,id FROM items /*BEGIN*/ WHERE /*IF id != null*/ id=/*id*/1 /*END*/ /*END*/ ORDER BY id`)
	for _, test := range []struct {
		name   string
		params map[string]interface{}
		want   string
	}{
		{"provided", map[string]interface{}{"id": 2}, `{"success":true,"status":200,"result":[{"id":2,"path":"\\"}]}`},
		{"absent", nil, `{"success":true,"status":200,"result":[{"id":1,"path":"\\"},{"id":2,"path":"\\"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := executeSQLAPI("test", []string{path}, test.params)
			if err != nil || string(body) != test.want {
				t.Fatalf("body=%s err=%v, want %s", body, err, test.want)
			}
		})
	}
}

func TestSQLReviewCTEResults(t *testing.T) {
	setTestSQLiteDB(t)
	for _, alias := range []string{"updated_items", "inserted_items", "deleted_items"} {
		t.Run(alias, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cte.sql")
			writeTestFile(t, path, fmt.Sprintf(`WITH %s AS (SELECT 42 AS id) SELECT id FROM %s`, alias, alias))
			body, err := executeSQLAPI("test", []string{path}, nil)
			if err != nil || string(body) != `{"success":true,"status":200,"result":[{"id":42}]}` {
				t.Fatalf("body=%s err=%v", body, err)
			}
		})
	}
}

func TestPrepareQueryWithParamsScansJSONDocumentCommentDefaults(t *testing.T) {
	query, args, err := prepareQueryWithParams(
		`INSERT INTO hoge2 VALUES /*doc*/{"id":9, "name":"たまこ"};`,
		map[string]interface{}{"doc": map[string]interface{}{"id": float64(36), "name": "サブロー"}},
	)
	if err != nil {
		t.Fatal(err)
	}

	if query != `INSERT INTO hoge2 VALUES ?;` {
		t.Fatalf("query = %q", query)
	}
	if len(args) != 1 || args[0] != `{"id":36,"name":"サブロー"}` {
		t.Fatalf("args = %#v", args)
	}
}

func TestProcessWhereBlockDropsBeginBlockWhenNestedIFFalse(t *testing.T) {
	query := `SELECT
  id AS id,
  name AS name
FROM hoge2
/*BEGIN*/
WHERE
  /*IF id != null*/ id = /*id*/3 /*END*/
/*END*/
;`

	got := processWhereBlock(query, map[string]interface{}{})

	if strings.Contains(got, "WHERE") {
		t.Fatalf("query should not contain WHERE when id is absent:\n%s", got)
	}
	if !strings.Contains(got, "FROM hoge2") || !strings.Contains(got, ";") {
		t.Fatalf("query lost expected base SQL:\n%s", got)
	}
}

func TestProcessWhereBlockKeepsBeginBlockWhenNestedIFTrue(t *testing.T) {
	query := `SELECT
  id AS id,
  name AS name
FROM hoge2
/*BEGIN*/
WHERE
  /*IF id != null*/ id = /*id*/3 /*END*/
/*END*/
;`

	got := processWhereBlock(query, map[string]interface{}{"id": "3"})

	if !strings.Contains(got, "WHERE") || !strings.Contains(got, "id = /*id*/3") {
		t.Fatalf("query should keep WHERE when id is present:\n%s", got)
	}
}

func TestBasicAuthAllowsOnlyConfiguredCredentials(t *testing.T) {
	cfg := Config{BasicAuth: BasicAuthConfig{Username: "nyan", Password: "secret"}}
	called := false
	handler := basicAuth(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}, cfg)

	tests := []struct {
		name       string
		username   string
		password   string
		setAuth    bool
		wantStatus int
	}{
		{name: "missing", wantStatus: http.StatusUnauthorized},
		{name: "wrong password", username: "nyan", password: "wrong", setAuth: true, wantStatus: http.StatusUnauthorized},
		{name: "accepted", username: "nyan", password: "secret", setAuth: true, wantStatus: http.StatusNoContent},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called = false
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.setAuth {
				req.SetBasicAuth(tt.username, tt.password)
			}
			rec := httptest.NewRecorder()
			handler(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body=%q", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if called != (tt.wantStatus == http.StatusNoContent) {
				t.Fatalf("next handler called = %t", called)
			}
			if tt.wantStatus == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("WWW-Authenticate header is missing")
			}
		})
	}
}

func TestRowsToJSONConvertsBlobsAndNulls(t *testing.T) {
	testDB := setTestSQLiteDB(t)
	rows, err := testDB.Query(`SELECT CAST('{"ok":true}' AS BLOB) AS document, CAST('plain' AS BLOB) AS text_value, NULL AS empty_value`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	data, err := RowsToJSON(rows)
	if err != nil {
		t.Fatalf("RowsToJSON() error = %v", err)
	}
	var result []map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("json.Unmarshal(%q) error = %v", data, err)
	}
	if len(result) != 1 {
		t.Fatalf("row count = %d, want 1", len(result))
	}
	document, ok := result[0]["document"].(map[string]interface{})
	if !ok || document["ok"] != true {
		t.Fatalf("document = %#v, want parsed JSON object", result[0]["document"])
	}
	if result[0]["text_value"] != "plain" {
		t.Fatalf("text_value = %#v, want plain", result[0]["text_value"])
	}
	if result[0]["empty_value"] != nil {
		t.Fatalf("empty_value = %#v, want nil", result[0]["empty_value"])
	}
}

func TestHandleRequestExecutesSQLAPI(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	sqlPath := filepath.Join(t.TempDir(), "lookup.sql")
	writeTestFile(t, sqlPath, `SELECT /*id*/0 AS id, CAST('{"source":"http"}' AS BLOB) AS metadata`)
	setTestSQLFiles(t, map[string]APIConfig{
		"lookup": {SQL: []string{sqlPath}, Description: "lookup"},
	})

	req := httptest.NewRequest(http.MethodGet, "/lookup?id=42", nil)
	rec := httptest.NewRecorder()
	handleRequest(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
	}
	var response struct {
		Success bool                     `json:"success"`
		Status  int                      `json:"status"`
		Result  []map[string]interface{} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response %q: %v", rec.Body.String(), err)
	}
	if !response.Success || response.Status != http.StatusOK || len(response.Result) != 1 {
		t.Fatalf("response = %#v", response)
	}
	if fmt.Sprint(response.Result[0]["id"]) != "42" {
		t.Fatalf("id = %#v, want 42", response.Result[0]["id"])
	}
	metadata, ok := response.Result[0]["metadata"].(map[string]interface{})
	if !ok || metadata["source"] != "http" {
		t.Fatalf("metadata = %#v", response.Result[0]["metadata"])
	}
}

func TestHandleJSONRPCExecutesSQLAPI(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	sqlPath := filepath.Join(t.TempDir(), "lookup.sql")
	writeTestFile(t, sqlPath, `SELECT /*id*/0 AS id`)
	setTestSQLFiles(t, map[string]APIConfig{
		"lookup": {SQL: []string{sqlPath}},
	})

	req := httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","method":"lookup","params":{"id":42},"id":7}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handleJSONRPC(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", rec.Code, rec.Body.String())
	}
	var response map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to decode response %q: %v", rec.Body.String(), err)
	}
	if response["jsonrpc"] != "2.0" || fmt.Sprint(response["id"]) != "7" {
		t.Fatalf("JSON-RPC envelope = %#v", response)
	}
	result, ok := response["result"].(map[string]interface{})
	if !ok || result["success"] != true {
		t.Fatalf("result = %#v", response["result"])
	}
	rows, ok := result["result"].([]interface{})
	if !ok || len(rows) != 1 {
		t.Fatalf("SQL rows = %#v", result["result"])
	}
}

func TestHandleJSONRPCRejectsInvalidJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":`))
	rec := httptest.NewRecorder()
	handleJSONRPC(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%q", rec.Code, rec.Body.String())
	}
	var response JSONRPCResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error == nil || response.Error.Code != -32700 {
		t.Fatalf("error = %#v, want parse error", response.Error)
	}
}

func TestRunScriptUsesParamsAndCommits(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	scriptPath := writeTestScript(t, `JSON.stringify({success: true, value: nyanAllParams.value});`)

	result, err := runScript([]string{scriptPath}, map[string]interface{}{"value": "hello"})
	if err != nil {
		t.Fatalf("runScript() error = %v", err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal([]byte(result), &decoded); err != nil {
		t.Fatalf("runScript() result = %q: %v", result, err)
	}
	if decoded["success"] != true || decoded["value"] != "hello" {
		t.Fatalf("runScript() result = %#v", decoded)
	}
}

func TestCallNyanAPIFromVMExecutesSQL(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	sqlPath := filepath.Join(t.TempDir(), "lookup.sql")
	writeTestFile(t, sqlPath, `SELECT /*name*/'unknown' AS name`)
	setTestSQLFiles(t, map[string]APIConfig{
		"lookup": {SQL: []string{sqlPath}},
	})

	result, err := callNyanAPIFromVM("lookup", map[string]interface{}{"name": "mike"})
	if err != nil {
		t.Fatalf("callNyanAPIFromVM() error = %v", err)
	}
	var response struct {
		Success bool                     `json:"success"`
		Result  []map[string]interface{} `json:"result"`
	}
	if err := json.Unmarshal([]byte(result), &response); err != nil {
		t.Fatalf("failed to decode %q: %v", result, err)
	}
	if !response.Success || len(response.Result) != 1 || response.Result[0]["name"] != "mike" {
		t.Fatalf("response = %#v", response)
	}
}

func TestHubBroadcastsToRequestedChannel(t *testing.T) {
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleWebSocketWithSnapshot(&APIConfigSnapshot{}, w, r)
	}))
	t.Cleanup(server.Close)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/sub/updates"
	headers := http.Header{"Origin": []string{"https://example.invalid"}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err != nil {
		t.Fatalf("WebSocket dial failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	waitForCondition(t, "WebSocket client registration", func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return len(hub.clients["sub/updates"]) == 1
	})
	hub.mu.Lock()
	_, shortened := hub.clients["updates"]
	hub.mu.Unlock()
	if shortened {
		t.Fatal("mounted WebSocket channel was shortened to its last segment")
	}
	hub.Broadcast("sub/updates", []byte("hello"))
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	messageType, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("WebSocket read failed: %v", err)
	}
	if messageType != websocket.TextMessage || string(message) != "hello" {
		t.Fatalf("message type=%d body=%q", messageType, message)
	}
}

func TestHTTPClientHelpers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			user, pass, ok := r.BasicAuth()
			if !ok || user != "nyan" || pass != "secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte("get-ok"))
		case http.MethodPost:
			if r.Header.Get("X-Nyan-Test") != "yes" {
				http.Error(w, "missing header", http.StatusBadRequest)
				return
			}
			var body map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["value"] != "post" {
				http.Error(w, "invalid body", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte("post-ok"))
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	getResult, err := getAPI(server.URL, "nyan", "secret")
	if err != nil || getResult != "get-ok" {
		t.Fatalf("getAPI() result=%q error=%v", getResult, err)
	}
	postResult, err := jsonAPI(server.URL, []byte(`{"value":"post"}`), "", "", map[string]string{"X-Nyan-Test": "yes"})
	if err != nil || postResult != "post-ok" {
		t.Fatalf("jsonAPI() result=%q error=%v", postResult, err)
	}
}

func TestQueryClassification(t *testing.T) {
	tests := []struct {
		query         string
		wantSelect    bool
		wantReturning bool
	}{
		{query: "SELECT 1", wantSelect: true},
		{query: "  with values_cte as (select 1) select * from values_cte", wantSelect: true},
		{query: "UPDATE items SET name = 'x'", wantSelect: false},
		{query: "WITH updated AS (UPDATE items SET name = 'x' RETURNING id) SELECT id FROM updated", wantSelect: true},
		{query: "WITH updated_items AS (SELECT 1 AS id) SELECT id FROM updated_items", wantSelect: true},
		{query: "WITH selected AS (SELECT 1 AS id) UPDATE items SET name = 'x' WHERE id IN (SELECT id FROM selected)"},
		{query: "WITH updated AS (UPDATE items SET name = 'x' RETURNING id) DELETE FROM items WHERE id IN (SELECT id FROM updated)"},
		{query: "WITH selected AS (SELECT 1 AS id) DELETE FROM items WHERE id IN (SELECT id FROM selected) RETURNING id", wantReturning: true},
		{query: "INSERT INTO items(name) VALUES ('x') RETURNING id", wantReturning: true},
	}
	for _, tt := range tests {
		if got := isSelectQuery(tt.query); got != tt.wantSelect {
			t.Errorf("isSelectQuery(%q) = %t, want %t", tt.query, got, tt.wantSelect)
		}
		if got := isReturningQuery(tt.query); got != tt.wantReturning {
			t.Errorf("isReturningQuery(%q) = %t, want %t", tt.query, got, tt.wantReturning)
		}
	}
}

func TestMetadataParsers(t *testing.T) {
	sqlPath := filepath.Join(t.TempDir(), "metadata.sql")
	writeTestFile(t, sqlPath, `SELECT /*count*/'10' AS count, /*ratio*/"1.5" AS ratio, /*name*/'nyan' AS name`)
	params, err := parseSQLParams([]string{sqlPath})
	if err != nil {
		t.Fatal(err)
	}
	if params["count"] != 10 || params["ratio"] != 1.5 || params["name"] != "nyan" {
		t.Fatalf("params = %#v", params)
	}

	scriptPath := writeTestScript(t, `
const nyanAcceptedParams = {"name":"default"};
`)
	accepted, err := parseScriptAcceptedParams(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if accepted["name"] != "default" {
		t.Fatalf("accepted=%#v", accepted)
	}
}

func TestParseStaticJavaScriptValueConvertsJSONCompatibleLiterals(t *testing.T) {
	source := `{
  $schema: "https://json-schema.org/draft/2020-12/schema",
  type: "object",
  properties: {
    id: {type: "integer", minimum: -10},
    ratio: {type: "number", examples: [1.5, +2]},
    enabled: {type: "boolean", default: false},
    note: {default: null},
    names: {type: "array", items: {type: "string"}}
  },
  required: ["id"],
  additionalProperties: false
}`

	got, err := parseStaticJavaScriptValue("schema.js", source)
	if err != nil {
		t.Fatalf("parseStaticJavaScriptValue() error = %v", err)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var normalizedGot interface{}
	if err := json.Unmarshal(encoded, &normalizedGot); err != nil {
		t.Fatal(err)
	}
	var want interface{}
	if err := json.Unmarshal([]byte(`{
      "$schema":"https://json-schema.org/draft/2020-12/schema",
      "type":"object",
      "properties":{
        "id":{"type":"integer","minimum":-10},
        "ratio":{"type":"number","examples":[1.5,2]},
        "enabled":{"type":"boolean","default":false},
        "note":{"default":null},
        "names":{"type":"array","items":{"type":"string"}}
      },
      "required":["id"],
      "additionalProperties":false
    }`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(normalizedGot, want) {
		t.Fatalf("static value = %#v, want %#v", normalizedGot, want)
	}
}

func TestParseStaticJavaScriptValueRejectsDynamicAndNonJSONValues(t *testing.T) {
	tests := []struct {
		name   string
		source string
		want   string
	}{
		{name: "function call", source: `{value: createSchema()}`, want: `$.value: function calls are not supported`},
		{name: "identifier reference", source: `{type: schemaType}`, want: `$.type: identifier references are not supported`},
		{name: "object spread", source: `{...commonSchema}`, want: `spread properties are not supported`},
		{name: "array spread", source: `[...values]`, want: `$[0]: spread elements are not supported`},
		{name: "conditional", source: `condition ? {} : []`, want: `conditional expressions are not supported`},
		{name: "computed property", source: `{[key]: 1}`, want: `computed property names are not supported`},
		{name: "shorthand property", source: `{id}`, want: `shorthand properties are not supported`},
		{name: "getter", source: `{get id() { return 1; }}`, want: `property kind "get" is not supported`},
		{name: "template literal", source: "`object`", want: `template literals are not supported`},
		{name: "array hole", source: `[1,,2]`, want: `$[1]: array holes are not supported`},
		{name: "bigint", source: `1n`, want: `numeric value *big.Int is not JSON-compatible`},
		{name: "infinity", source: `1e400`, want: `non-finite numbers are not JSON-compatible`},
		{name: "duplicate property", source: `{id: 1, id: 2}`, want: `duplicate property "id"`},
		{name: "numeric property", source: `{1: "value"}`, want: `property names must be strings`},
		{name: "unsupported unary", source: `!true`, want: `unary operator "!" is not supported`},
		{name: "unary identifier", source: `-value`, want: `unary "-" requires a numeric literal`},
		{name: "computed expression", source: `1 + 2`, want: `computed expressions are not supported`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseStaticJavaScriptValue("schema.js", tt.source)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseStaticJavaScriptValue() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestParseStaticJavaScriptValueReportsParserErrors(t *testing.T) {
	_, err := parseStaticJavaScriptValue("broken-schema.js", `{type: }`)
	if err == nil {
		t.Fatal("parseStaticJavaScriptValue() error = nil, want parser error")
	}
	if !strings.Contains(err.Error(), "broken-schema.js") {
		t.Fatalf("parseStaticJavaScriptValue() error = %v, want filename", err)
	}
}

func TestExtractStaticJavaScriptObjectConstantReadsTopLevelConst(t *testing.T) {
	source := []byte(`
const helper = "unchanged";
const nyanInputSchema = {
  type: "object",
  properties: {
    id: {type: "integer", minimum: -1}
  },
  required: ["id"],
  additionalProperties: false
};

function checkInput() {
  return nyanAllParams.id !== undefined;
}
`)

	got, found, err := extractStaticJavaScriptObjectConstant("param-check.js", source, "nyanInputSchema")
	if err != nil {
		t.Fatalf("extractStaticJavaScriptObjectConstant() error = %v", err)
	}
	if !found {
		t.Fatal("extractStaticJavaScriptObjectConstant() found = false, want true")
	}
	if got["type"] != "object" || got["additionalProperties"] != false {
		t.Fatalf("schema = %#v", got)
	}
	if _, exists := got["$schema"]; exists {
		t.Fatal("$schema was added to a schema that omitted it")
	}
	properties, ok := got["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("properties = %#v", got["properties"])
	}
	id, ok := properties["id"].(map[string]interface{})
	if !ok || id["type"] != "integer" || id["minimum"] != int64(-1) {
		t.Fatalf("id schema = %#v", properties["id"])
	}
}

func TestReadStaticJavaScriptObjectConstantPreservesSchemaKeyword(t *testing.T) {
	path := writeTestScript(t, `
const ignored = null, nyanOutputSchema = {
  $schema: "https://json-schema.org/draft/2020-12/schema",
  type: "object",
  properties: {
    success: {const: true}
  }
};
`)

	got, found, err := readStaticJavaScriptObjectConstant(path, "nyanOutputSchema")
	if err != nil {
		t.Fatalf("readStaticJavaScriptObjectConstant() error = %v", err)
	}
	if !found {
		t.Fatal("readStaticJavaScriptObjectConstant() found = false, want true")
	}
	if got["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("$schema = %#v", got["$schema"])
	}
}

func TestExtractStaticJavaScriptObjectConstantReturnsNotFound(t *testing.T) {
	source := []byte(`
const nyanInputSchemaExample = {type: "object"};
function makeCheck() {
  const nyanInputSchema = {type: "array"};
  return nyanInputSchema;
}
`)

	got, found, err := extractStaticJavaScriptObjectConstant("without-schema.js", source, "nyanInputSchema")
	if err != nil {
		t.Fatalf("extractStaticJavaScriptObjectConstant() error = %v", err)
	}
	if found || got != nil {
		t.Fatalf("schema = %#v, found=%t; want nil, false", got, found)
	}
}

func TestExtractStaticJavaScriptObjectConstantRejectsInvalidDeclarations(t *testing.T) {
	tests := []struct {
		name   string
		source string
		want   string
	}{
		{name: "let declaration", source: `let nyanInputSchema = {};`, want: `must be declared with const`},
		{name: "var declaration", source: `var nyanInputSchema = {};`, want: `must be declared with const`},
		{name: "array value", source: `const nyanInputSchema = [];`, want: `must be a static object literal`},
		{name: "null value", source: `const nyanInputSchema = null;`, want: `must be a static object literal`},
		{name: "function call", source: `const nyanInputSchema = createSchema();`, want: `function calls are not supported`},
		{name: "identifier reference", source: `const schema = {}; const nyanInputSchema = schema;`, want: `identifier references are not supported`},
		{name: "spread", source: `const nyanInputSchema = {...commonSchema};`, want: `spread properties are not supported`},
		{name: "duplicate", source: `const nyanInputSchema = {}; const nyanInputSchema = {};`, want: `nyanInputSchema`},
		{name: "syntax error", source: `const nyanInputSchema = {type: };`, want: `invalid-schema.js`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := extractStaticJavaScriptObjectConstant("invalid-schema.js", []byte(tt.source), "nyanInputSchema")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("extractStaticJavaScriptObjectConstant() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestExtractStaticJavaScriptObjectConstantValidatesArgumentsAndReadErrors(t *testing.T) {
	if _, _, err := extractStaticJavaScriptObjectConstant("schema.js", []byte(`const value = {};`), " "); err == nil {
		t.Fatal("empty constant name error = nil")
	}
	missingPath := filepath.Join(t.TempDir(), "missing.js")
	if _, _, err := readStaticJavaScriptObjectConstant(missingPath, "nyanInputSchema"); err == nil || !strings.Contains(err.Error(), missingPath) {
		t.Fatalf("missing file error = %v", err)
	}
}

func TestGenerateSQLInputSchemaFromSourcesInfersTypesAndRequired(t *testing.T) {
	schema := generateSQLInputSchemaFromSources([]string{`
SELECT *
FROM items
/*BEGIN*/
WHERE tenant_id = /*tenant_id*/1
  AND id = /*id*/42
  AND price >= /*price*/1.5
  AND name = /*name*/'cat'
  AND enabled = /*enabled*/true
  AND status IN (/*statuses*/'active')
  /*IF category != null*/
  AND category = /*category*/'book'
  /*END*/
	  /*IF	include_deleted != null*/
  AND deleted = false
  /*END*/
/*END*/
`})

	want := map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"tenant_id":       map[string]interface{}{"type": "integer", "examples": []interface{}{int64(1)}},
			"id":              map[string]interface{}{"type": "integer", "examples": []interface{}{int64(42)}},
			"price":           map[string]interface{}{"type": "number", "examples": []interface{}{1.5}},
			"name":            map[string]interface{}{"type": "string", "examples": []interface{}{"cat"}},
			"enabled":         map[string]interface{}{"type": "boolean", "examples": []interface{}{true}},
			"statuses":        map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}, "examples": []interface{}{[]interface{}{"active"}}},
			"category":        map[string]interface{}{"type": "string", "examples": []interface{}{"book"}},
			"include_deleted": map[string]interface{}{},
		},
		"required":             []string{"enabled", "id", "name", "price", "statuses", "tenant_id"},
		"additionalProperties": true,
	}
	if !reflect.DeepEqual(schema, want) {
		t.Fatalf("generateSQLInputSchemaFromSources() = %#v, want %#v", schema, want)
	}
	for name, property := range schema["properties"].(map[string]interface{}) {
		if _, exists := property.(map[string]interface{})["default"]; exists {
			t.Fatalf("property %q unexpectedly contains default: %#v", name, property)
		}
	}
}

func TestGenerateSQLInputSchemaFromSourcesMergesFilesAndFallsBackOnConflicts(t *testing.T) {
	schema := generateSQLInputSchemaFromSources([]string{
		`SELECT * FROM items WHERE id = /*id*/1 AND value = /*conflict*/1`,
		`SELECT * FROM items /*IF id != null*/ WHERE id = /*id*/1 /*END*/ AND value = /*conflict*/'one' /*IF optional != null*/ AND flag = /*optional*/false /*END*/`,
	})

	properties := schema["properties"].(map[string]interface{})
	if got := properties["id"]; !reflect.DeepEqual(got, map[string]interface{}{"type": "integer", "examples": []interface{}{int64(1)}}) {
		t.Fatalf("id schema = %#v", got)
	}
	if got := properties["conflict"]; !reflect.DeepEqual(got, map[string]interface{}{}) {
		t.Fatalf("conflicting schema = %#v, want empty schema", got)
	}
	if got := properties["optional"]; !reflect.DeepEqual(got, map[string]interface{}{"type": "boolean", "examples": []interface{}{false}}) {
		t.Fatalf("optional schema = %#v", got)
	}
	if got := schema["required"]; !reflect.DeepEqual(got, []string{"conflict", "id"}) {
		t.Fatalf("required = %#v", got)
	}
}

func TestGenerateSQLInputSchemaFromSourcesIgnoresQuotedAndLineCommentMarkers(t *testing.T) {
	schema := generateSQLInputSchemaFromSources([]string{`
SELECT '/*quoted*/1', "/*identifier*/2", ` + "`/*backtick*/3`" + `
-- WHERE ignored = /*line_comment*/4
WHERE real = /*real*/5
`})

	properties := schema["properties"].(map[string]interface{})
	if len(properties) != 1 {
		t.Fatalf("properties = %#v, want only real", properties)
	}
	if _, exists := properties["real"]; !exists {
		t.Fatalf("properties = %#v, want real", properties)
	}
}

func TestGenerateSQLInputSchemaReadsFilesAndReportsErrors(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.sql")
	second := filepath.Join(dir, "second.sql")
	writeTestFile(t, first, `SELECT /*first*/1`)
	writeTestFile(t, second, `SELECT /*second*/'two'`)

	schema, err := generateSQLInputSchema([]string{first, second})
	if err != nil {
		t.Fatalf("generateSQLInputSchema() error = %v", err)
	}
	properties := schema["properties"].(map[string]interface{})
	if len(properties) != 2 {
		t.Fatalf("properties = %#v", properties)
	}

	missing := filepath.Join(dir, "missing.sql")
	if _, err := generateSQLInputSchema([]string{missing}); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing file error = %v", err)
	}
}

func TestGenerateSQLInputSchemaFromSourcesWithoutParameters(t *testing.T) {
	schema := generateSQLInputSchemaFromSources([]string{`SELECT 1`})
	want := map[string]interface{}{
		"type":                 "object",
		"properties":           map[string]interface{}{},
		"additionalProperties": true,
	}
	if !reflect.DeepEqual(schema, want) {
		t.Fatalf("schema = %#v, want %#v", schema, want)
	}
}

func TestGenerateSQLOutputSchemaFromSourceExtractsSelectColumns(t *testing.T) {
	schema := generateSQLOutputSchemaFromSource(`
WITH source AS (
  SELECT id, name FROM items
)
SELECT DISTINCT
  source.id,
  source.name AS display_name,
  COUNT(*) AS "totalCount",
  'fixed' AS [label]
FROM source
GROUP BY source.id, source.name
`)

	want := sqlResponseOutputSchema(map[string]interface{}{
		"type": "array",
		"items": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":           map[string]interface{}{},
				"display_name": map[string]interface{}{},
				"totalCount":   map[string]interface{}{},
				"label":        map[string]interface{}{},
			},
			"required":             []string{"id", "display_name", "totalCount", "label"},
			"additionalProperties": false,
		},
	})
	if !reflect.DeepEqual(schema, want) {
		t.Fatalf("generateSQLOutputSchemaFromSource() = %#v, want %#v", schema, want)
	}
}

func TestGenerateSQLOutputSchemaFromSourceExtractsReturningColumns(t *testing.T) {
	schema := generateSQLOutputSchemaFromSource(`
UPDATE items
SET name = /*name*/'cat'
WHERE id = /*id*/1
RETURNING id, updated_at AS "updatedAt"
`)

	result := schema["properties"].(map[string]interface{})["result"].(map[string]interface{})
	items := result["items"].(map[string]interface{})
	wantProperties := map[string]interface{}{
		"id":        map[string]interface{}{},
		"updatedAt": map[string]interface{}{},
	}
	if !reflect.DeepEqual(items["properties"], wantProperties) {
		t.Fatalf("RETURNING properties = %#v, want %#v", items["properties"], wantProperties)
	}
	if !reflect.DeepEqual(items["required"], []string{"id", "updatedAt"}) || items["additionalProperties"] != false {
		t.Fatalf("RETURNING items = %#v", items)
	}
}

func TestGenerateSQLOutputSchemaFromSourceMatchesMutationResponse(t *testing.T) {
	schema := generateSQLOutputSchemaFromSource(`DELETE FROM items WHERE id = /*id*/1`)
	want := sqlResponseOutputSchema(map[string]interface{}{
		"type":                 "object",
		"additionalProperties": false,
	})
	if !reflect.DeepEqual(schema, want) {
		t.Fatalf("mutation schema = %#v, want %#v", schema, want)
	}
}

func TestGenerateSQLOutputSchemaFromSourceFallsBackForUnsafeColumns(t *testing.T) {
	tests := []struct {
		name string
		sql  string
	}{
		{name: "wildcard", sql: `SELECT * FROM items`},
		{name: "qualified wildcard", sql: `SELECT items.* FROM items`},
		{name: "expression without alias", sql: `SELECT COUNT(*) FROM items`},
		{name: "implicit alias", sql: `SELECT id item_id FROM items`},
		{name: "duplicate name", sql: `SELECT first.id, second.id FROM first JOIN second ON true`},
		{name: "conditional column", sql: `SELECT id /*IF include_name != null*/, name /*END*/ FROM items`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := generateSQLOutputSchemaFromSource(tt.sql)
			result := schema["properties"].(map[string]interface{})["result"].(map[string]interface{})
			items := result["items"].(map[string]interface{})
			if items["additionalProperties"] != true {
				t.Fatalf("items = %#v, want unrestricted properties", items)
			}
			if _, exists := items["properties"]; exists {
				t.Fatalf("items = %#v, properties must be omitted", items)
			}
			if _, exists := items["required"]; exists {
				t.Fatalf("items = %#v, required must be omitted", items)
			}
		})
	}
}

func TestGenerateSQLOutputSchemaUsesLastSQL(t *testing.T) {
	schema := generateSQLOutputSchemaFromSources([]string{
		`SELECT old_id FROM old_items`,
		`SELECT new_id, new_name AS name FROM new_items`,
	})
	result := schema["properties"].(map[string]interface{})["result"].(map[string]interface{})
	items := result["items"].(map[string]interface{})
	if got := items["required"]; !reflect.DeepEqual(got, []string{"new_id", "name"}) {
		t.Fatalf("last SQL required = %#v", got)
	}
}

func TestGenerateSQLOutputSchemaReadsOnlyLastFileAndReportsErrors(t *testing.T) {
	dir := t.TempDir()
	missingEarlier := filepath.Join(dir, "unused-missing.sql")
	last := filepath.Join(dir, "last.sql")
	writeTestFile(t, last, `SELECT id AS item_id FROM items`)

	schema, err := generateSQLOutputSchema([]string{missingEarlier, last})
	if err != nil {
		t.Fatalf("generateSQLOutputSchema() error = %v", err)
	}
	result := schema["properties"].(map[string]interface{})["result"].(map[string]interface{})
	items := result["items"].(map[string]interface{})
	if got := items["required"]; !reflect.DeepEqual(got, []string{"item_id"}) {
		t.Fatalf("required = %#v", got)
	}

	missingLast := filepath.Join(dir, "missing-last.sql")
	if _, err := generateSQLOutputSchema([]string{last, missingLast}); err == nil || !strings.Contains(err.Error(), missingLast) {
		t.Fatalf("missing last file error = %v", err)
	}
}

func TestGenerateSQLOutputSchemaWithoutSQLReturnsUnknownSchema(t *testing.T) {
	if got := generateSQLOutputSchemaFromSources(nil); !reflect.DeepEqual(got, map[string]interface{}{}) {
		t.Fatalf("empty sources schema = %#v", got)
	}
	got, err := generateSQLOutputSchema(nil)
	if err != nil || !reflect.DeepEqual(got, map[string]interface{}{}) {
		t.Fatalf("empty files schema = %#v, error = %v", got, err)
	}
}

func TestResolveAPISchemaAppliesPriorityAndSources(t *testing.T) {
	dir := t.TempDir()
	paramCheck := filepath.Join(dir, "param-check.js")
	outCheckWithoutSchema := filepath.Join(dir, "out-check.js")
	sqlPath := filepath.Join(dir, "query.sql")
	legacyScript := filepath.Join(dir, "legacy.js")
	writeTestFile(t, paramCheck, `
const nyanInputSchema = {
  $schema: "https://json-schema.org/draft/2020-12/schema",
  type: "object",
  properties: {explicit_id: {type: "integer"}},
  required: ["explicit_id"]
};
`)
	writeTestFile(t, outCheckWithoutSchema, `({success: true, status: 200});`)
	writeTestFile(t, sqlPath, `SELECT id AS id, name AS name FROM items WHERE id = /*sql_id*/1`)
	writeTestFile(t, legacyScript, `
const nyanAcceptedParams = {legacy_id:1,price:1.5,enabled:true,tags:["a","b"],nested:{name:"cat"}};
`)

	explicit, err := resolveAPISchema(APIConfig{
		ParamCheck: paramCheck,
		OutCheck:   outCheckWithoutSchema,
		SQL:        []string{sqlPath},
	})
	if err != nil {
		t.Fatalf("resolveAPISchema(explicit) error = %v", err)
	}
	if explicit.InputSource != schemaSourceParamCheck || explicit.OutputSource != schemaSourceSQL {
		t.Fatalf("explicit sources = input:%q output:%q", explicit.InputSource, explicit.OutputSource)
	}
	if explicit.Input["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("explicit input schema = %#v", explicit.Input)
	}
	if _, exists := explicit.Input["sql_id"]; exists {
		t.Fatalf("SQL input unexpectedly replaced explicit schema: %#v", explicit.Input)
	}
	result := explicit.Output["properties"].(map[string]interface{})["result"].(map[string]interface{})
	items := result["items"].(map[string]interface{})
	if !reflect.DeepEqual(items["required"], []string{"id", "name"}) {
		t.Fatalf("SQL output required = %#v", items["required"])
	}

	legacy, err := resolveAPISchema(APIConfig{Script: legacyScript})
	if err != nil {
		t.Fatalf("resolveAPISchema(legacy) error = %v", err)
	}
	if legacy.InputSource != schemaSourceScriptLegacy || legacy.OutputSource != schemaSourceUnknown {
		t.Fatalf("legacy sources = input:%q output:%q", legacy.InputSource, legacy.OutputSource)
	}
	legacyProperties := legacy.Input["properties"].(map[string]interface{})
	if legacyProperties["legacy_id"].(map[string]interface{})["type"] != "integer" || legacyProperties["price"].(map[string]interface{})["type"] != "number" {
		t.Fatalf("legacy input properties = %#v", legacyProperties)
	}
	if legacyProperties["nested"].(map[string]interface{})["type"] != "object" {
		t.Fatalf("nested legacy input = %#v", legacyProperties["nested"])
	}
	if _, exists := legacy.Input["required"]; exists {
		t.Fatalf("legacy input must not infer required: %#v", legacy.Input)
	}

	unknown, err := resolveAPISchema(APIConfig{})
	if err != nil {
		t.Fatalf("resolveAPISchema(unknown) error = %v", err)
	}
	if unknown.InputSource != schemaSourceUnknown || unknown.OutputSource != schemaSourceUnknown || len(unknown.Input) != 0 || len(unknown.Output) != 0 {
		t.Fatalf("unknown schema = %#v", unknown)
	}
}

func TestLegacyValueSchemaFallsBackSafelyForMixedArrays(t *testing.T) {
	schema := legacyInputSchema(map[string]interface{}{
		"nested":  map[string]interface{}{"name": "cat"},
		"mixed":   []interface{}{float64(1), "two"},
		"empty":   []interface{}{},
		"unknown": nil,
	})
	properties := schema["properties"].(map[string]interface{})
	nested := properties["nested"].(map[string]interface{})
	if nested["type"] != "object" {
		t.Fatalf("nested schema = %#v", nested)
	}
	mixed := properties["mixed"].(map[string]interface{})
	if mixed["type"] != "array" || !reflect.DeepEqual(mixed["items"], map[string]interface{}{}) {
		t.Fatalf("mixed schema = %#v", mixed)
	}
	empty := properties["empty"].(map[string]interface{})
	if empty["type"] != "array" || !reflect.DeepEqual(empty["items"], map[string]interface{}{}) {
		t.Fatalf("empty schema = %#v", empty)
	}
	if got := properties["unknown"]; !reflect.DeepEqual(got, map[string]interface{}{}) {
		t.Fatalf("unknown value schema = %#v", got)
	}
}

func TestHandleNyanDetailResolvesSchemasForMountedAPIs(t *testing.T) {
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "api.json")
	includedPath := filepath.Join(dir, "sub", "api.json")
	writeTestFile(t, rootPath, `{
  "unknown": {"description":"unknown"},
  "sub": {"type":"include","path":"./sub/api.json"}
}`)
	writeTestFile(t, includedPath, `{
  "item": {
    "paramCheck":"./check.js",
    "sql":["./query.sql"],
    "description":"included"
  }
}`)
	writeTestFile(t, filepath.Join(dir, "sub", "check.js"), `const nyanInputSchema = {type:"object", properties:{id:{type:"integer"}}};`)
	writeTestFile(t, filepath.Join(dir, "sub", "query.sql"), `SELECT id AS id FROM items WHERE id = /*id*/1`)

	result, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	if len(result.Snapshot.Files) != 2 {
		t.Fatalf("watched files = %#v, want only root and included api.json", result.Snapshot.Files)
	}
	recorder := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(result.Snapshot, recorder, httptest.NewRequest(http.MethodGet, "/nyan/sub/item", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("included detail status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	var detail map[string]interface{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail["api"] != "sub/item" {
		t.Fatalf("included detail API = %#v", detail["api"])
	}
	source := detail["schemaSource"].(map[string]interface{})
	if source["input"] != schemaSourceParamCheck || source["output"] != schemaSourceSQL {
		t.Fatalf("included detail schemaSource = %#v", source)
	}
}

func TestHandleNyanDetailReloadsSchemaOnEveryRequest(t *testing.T) {
	dir := t.TempDir()
	apiPath := filepath.Join(dir, "api.json")
	checkPath := filepath.Join(dir, "check.js")
	writeTestFile(t, checkPath, `const nyanInputSchema = {type:"object", properties:{id:{type:"integer"}}};`)
	writeTestFile(t, apiPath, `{"item":{"paramCheck":"./check.js","description":"live schema"}}`)
	snapshot := loadTestAPIConfig(t, apiPath).Snapshot

	first := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(snapshot, first, httptest.NewRequest(http.MethodGet, "/nyan/item", nil))
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"id"`) {
		t.Fatalf("first detail = status %d body %s", first.Code, first.Body.String())
	}

	writeTestFile(t, checkPath, `const nyanInputSchema = {type:"object", properties:{name:{type:"string"}}};`)
	second := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(snapshot, second, httptest.NewRequest(http.MethodGet, "/nyan/item", nil))
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), `"name"`) || strings.Contains(second.Body.String(), `"id"`) {
		t.Fatalf("second detail = status %d body %s", second.Code, second.Body.String())
	}
}

func TestInvalidExplicitSchemaDoesNotBlockAPIConfigReload(t *testing.T) {
	dir := t.TempDir()
	apiPath := filepath.Join(dir, "api.json")
	checkPath := filepath.Join(dir, "check.js")
	writeTestFile(t, checkPath, `const nyanInputSchema = createSchema();`)
	writeTestFile(t, apiPath, `{"item":{"paramCheck":"./check.js","description":"dynamic schema"}}`)
	setTestAPISnapshot(t, newAPIConfigSnapshot(nil, "", [sha256.Size]byte{}))

	_, reloaded, err := loadAndPublishAPIConfig(apiPath)
	if err != nil || !reloaded {
		t.Fatalf("config reload reloaded=%t error=%v", reloaded, err)
	}
	if got := currentAPISnapshot().Definitions["item"].Description; got != "dynamic schema" {
		t.Fatalf("published description = %q", got)
	}
	recorder := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(currentAPISnapshot(), recorder, httptest.NewRequest(http.MethodGet, "/nyan/item", nil))
	if recorder.Code != http.StatusInternalServerError || !strings.Contains(recorder.Body.String(), "function calls are not supported") {
		t.Fatalf("detail = status %d body %s", recorder.Code, recorder.Body.String())
	}
}

func TestCronScheduleNext(t *testing.T) {
	schedule, err := parseCronSchedule("*/15 9-10 * * 1-5")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2026, time.July, 20, 8, 59, 30, 0, time.UTC)
	want := time.Date(2026, time.July, 20, 9, 0, 0, 0, time.UTC)
	if got := schedule.next(after); !got.Equal(want) {
		t.Fatalf("next() = %s, want %s", got, want)
	}
}

func TestHandleNyanListsOnlyHTTPAPIs(t *testing.T) {
	oldConfig := config
	config = Config{Name: "NyanQL", Profile: "test", Version: "v-test"}
	t.Cleanup(func() { config = oldConfig })
	setTestSQLFiles(t, map[string]APIConfig{
		"http-api": {Description: "visible"},
		"job":      {Type: apiTypeSchedule, Description: "hidden"},
		"client":   {Type: apiTypeWSClient, Description: "hidden"},
	})

	rec := httptest.NewRecorder()
	handleNyan(rec, httptest.NewRequest(http.MethodGet, "/nyan/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%q", rec.Code, rec.Body.String())
	}
	var response NyanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Name != "NyanQL" || len(response.Apis) != 1 || response.Apis["http-api"].Description != "visible" {
		t.Fatalf("response = %#v", response)
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 4 {
		t.Fatalf("list response fields = %#v, want only name, profile, version, apis", raw)
	}
	for _, unexpected := range []string{"inputSchema", "outputSchema", "schemaSource"} {
		if _, exists := raw[unexpected]; exists {
			t.Fatalf("list response unexpectedly contains %q: %#v", unexpected, raw)
		}
	}
}

func TestHandleNyanReturnsEmptyAPIsObject(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{})
	recorder := httptest.NewRecorder()
	handleNyan(recorder, httptest.NewRequest(http.MethodGet, "/nyan/", nil))

	var response map[string]interface{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	apis, exists := response["apis"].(map[string]interface{})
	if !exists || len(apis) != 0 {
		t.Fatalf("apis = %#v, want existing empty object", response["apis"])
	}
}

func TestHandleNyanDetailPublishesExplicitSchemas(t *testing.T) {
	dir := t.TempDir()
	apiPath := filepath.Join(dir, "api.json")
	writeTestFile(t, filepath.Join(dir, "param-check.js"), `
const nyanInputSchema = {
  $schema: "https://json-schema.org/draft/2020-12/schema",
  type: "object",
  properties: {id: {type: "integer"}},
  required: ["id"],
  additionalProperties: false
};
`)
	writeTestFile(t, filepath.Join(dir, "out-check.js"), `
const nyanOutputSchema = {
  type: "object",
  properties: {success: {const: true}},
  required: ["success"]
};
`)
	writeTestFile(t, filepath.Join(dir, "query.sql"), `SELECT /*id*/1 AS id`)
	writeTestFile(t, apiPath, `{
  "item": {
    "paramCheck":"./param-check.js",
    "outCheck":"./out-check.js",
    "sql":["./query.sql"],
    "description":"explicit schemas"
  }
}`)
	snapshot := loadTestAPIConfig(t, apiPath).Snapshot

	recorder := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(snapshot, recorder, httptest.NewRequest(http.MethodGet, "/nyan/item", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	var response map[string]interface{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	source := response["schemaSource"].(map[string]interface{})
	if source["input"] != schemaSourceParamCheck || source["output"] != schemaSourceOutCheck {
		t.Fatalf("schemaSource = %#v", source)
	}
	input := response["inputSchema"].(map[string]interface{})
	if input["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("inputSchema = %#v", input)
	}
	output := response["outputSchema"].(map[string]interface{})
	if _, exists := output["$schema"]; exists {
		t.Fatalf("$schema was added to outputSchema: %#v", output)
	}
	if _, exists := response["nyanAcceptedParams"]; exists {
		t.Fatalf("nyanAcceptedParams must be omitted for an explicit input schema: %#v", response)
	}
}

func TestHandleNyanDetailPublishesLegacyAndUnknownSchemas(t *testing.T) {
	legacyScript := writeTestScript(t, `
const nyanAcceptedParams = {"id":1,"name":"cat"};
JSON.stringify({success:true});
`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"legacy":  {Script: legacyScript, Description: "legacy"},
		"unknown": {Description: "unknown"},
	}, "", [sha256.Size]byte{})

	legacyRecorder := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(snapshot, legacyRecorder, httptest.NewRequest(http.MethodGet, "/nyan/legacy", nil))
	if legacyRecorder.Code != http.StatusOK {
		t.Fatalf("legacy status = %d; body=%s", legacyRecorder.Code, legacyRecorder.Body.String())
	}
	var legacy map[string]interface{}
	if err := json.Unmarshal(legacyRecorder.Body.Bytes(), &legacy); err != nil {
		t.Fatal(err)
	}
	legacySource := legacy["schemaSource"].(map[string]interface{})
	if legacySource["input"] != schemaSourceScriptLegacy || legacySource["output"] != schemaSourceUnknown {
		t.Fatalf("legacy schemaSource = %#v", legacySource)
	}
	if legacy["nyanAcceptedParams"].(map[string]interface{})["name"] != "cat" {
		t.Fatalf("nyanAcceptedParams = %#v", legacy["nyanAcceptedParams"])
	}
	if _, exists := legacy["nyanOutputColumns"]; exists {
		t.Fatalf("nyanOutputColumns must be removed: %#v", legacy)
	}

	unknownRecorder := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(snapshot, unknownRecorder, httptest.NewRequest(http.MethodGet, "/nyan/unknown", nil))
	if unknownRecorder.Code != http.StatusOK {
		t.Fatalf("unknown status = %d; body=%s", unknownRecorder.Code, unknownRecorder.Body.String())
	}
	var unknown map[string]interface{}
	if err := json.Unmarshal(unknownRecorder.Body.Bytes(), &unknown); err != nil {
		t.Fatal(err)
	}
	unknownSource := unknown["schemaSource"].(map[string]interface{})
	if unknownSource["input"] != schemaSourceUnknown || unknownSource["output"] != schemaSourceUnknown {
		t.Fatalf("unknown schemaSource = %#v", unknownSource)
	}
	if len(unknown["inputSchema"].(map[string]interface{})) != 0 || len(unknown["outputSchema"].(map[string]interface{})) != 0 {
		t.Fatalf("unknown schemas = input:%#v output:%#v", unknown["inputSchema"], unknown["outputSchema"])
	}
}

func TestCheckAliasSchemaDoesNotEnableRuntimeValidation(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	apiPath := filepath.Join(dir, "api.json")
	writeTestFile(t, filepath.Join(dir, "check.js"), `
const nyanInputSchema = {
  type: "object",
  properties: {id: {type: "integer"}},
  required: ["id"],
  additionalProperties: false
};
({success: true, status: 200, error: null});
`)
	writeTestFile(t, filepath.Join(dir, "main.js"), `
JSON.stringify({success: true, status: 200, result: {id: nyanAllParams.id}});
`)
	writeTestFile(t, apiPath, `{
  "item": {
    "check":"./check.js",
    "script":"./main.js",
    "description":"check alias"
  }
	}`)
	snapshot := loadTestAPIConfig(t, apiPath).Snapshot
	resolved, err := resolveAPISchema(snapshot.Definitions["item"])
	if err != nil {
		t.Fatalf("resolveAPISchema() error = %v", err)
	}
	if got := resolved.InputSource; got != schemaSourceParamCheck {
		t.Fatalf("check alias input source = %q", got)
	}

	recorder := httptest.NewRecorder()
	handleRequestWithSnapshot(snapshot, recorder, httptest.NewRequest(http.MethodGet, "/?api=item&id=not-an-integer", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	var response map[string]interface{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	result := response["result"].(map[string]interface{})
	if result["id"] != "not-an-integer" {
		t.Fatalf("schema unexpectedly validated or converted input: %#v", response)
	}
}

func TestSaveBase64ToFileAndHashes(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "nested", "message.txt")
	if err := saveBase64ToFile(destination, "aGVsbG8="); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "hello" {
		t.Fatalf("content = %q, want hello", content)
	}
	if err := saveBase64ToFile(destination, "not-base64"); err == nil {
		t.Fatal("saveBase64ToFile() error = nil, want invalid base64 error")
	}
	if got := sha256Hash("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("sha256Hash(abc) = %q", got)
	}
	if got := sha1Hash("abc"); got != "a9993e364706816aba3e25717850c26c9cd0d89d" {
		t.Fatalf("sha1Hash(abc) = %q", got)
	}
}

func TestConnectDBRejectsUnsupportedDatabase(t *testing.T) {
	if _, err := connectDB(Config{DatabaseType: "unsupported"}); err == nil {
		t.Fatal("connectDB() error = nil, want unsupported database error")
	}
}

func TestRunScriptCommitsAndRollsBackNyanRunSQL(t *testing.T) {
	testDB := setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	if _, err := testDB.Exec(`CREATE TABLE items (name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	sqlPath := filepath.Join(t.TempDir(), "insert.sql")
	writeTestFile(t, sqlPath, `INSERT INTO items(name) VALUES (/*name*/'default')`)
	encodedPath, err := json.Marshal(sqlPath)
	if err != nil {
		t.Fatal(err)
	}

	commitScript := writeTestScript(t, fmt.Sprintf(`
nyanRunSQL(%s, {name: "committed"});
JSON.stringify({success: true});
`, encodedPath))
	if _, err := runScript([]string{commitScript}, nil); err != nil {
		t.Fatalf("committing script failed: %v", err)
	}

	rollbackScript := writeTestScript(t, fmt.Sprintf(`
nyanRunSQL(%s, {name: "rolled-back"});
throw new Error("stop");
`, encodedPath))
	if _, err := runScript([]string{rollbackScript}, nil); err == nil {
		t.Fatal("failing script error = nil")
	}

	rows, err := testDB.Query(`SELECT name FROM items ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"committed"}) {
		t.Fatalf("stored names = %#v, want only committed row", names)
	}
}

func TestHandleNyanDetailCombinesSQLAndScriptMetadata(t *testing.T) {
	sqlPath := filepath.Join(t.TempDir(), "detail.sql")
	writeTestFile(t, sqlPath, `SELECT /*id*/'1' AS id`)
	scriptPath := writeTestScript(t, `
const nyanAcceptedParams = {"name":"default"};
`)
	setTestSQLFiles(t, map[string]APIConfig{
		"detail": {
			SQL:         []string{sqlPath},
			Script:      scriptPath,
			Description: "detail API",
		},
	})

	rec := httptest.NewRecorder()
	handleNyanOrDetail(rec, httptest.NewRequest(http.MethodGet, "/nyan/detail", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%q", rec.Code, rec.Body.String())
	}
	var response struct {
		API                string                 `json:"api"`
		Description        string                 `json:"description"`
		NyanAcceptedParams map[string]interface{} `json:"nyanAcceptedParams"`
		InputSchema        map[string]interface{} `json:"inputSchema"`
		OutputSchema       map[string]interface{} `json:"outputSchema"`
		SchemaSource       struct {
			Input  string `json:"input"`
			Output string `json:"output"`
		} `json:"schemaSource"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.API != "detail" || response.Description != "detail API" {
		t.Fatalf("response = %#v", response)
	}
	if fmt.Sprint(response.NyanAcceptedParams["id"]) != "1" || response.NyanAcceptedParams["name"] != "default" {
		t.Fatalf("accepted params = %#v", response.NyanAcceptedParams)
	}
	if response.SchemaSource.Input != schemaSourceSQL || response.SchemaSource.Output != schemaSourceSQL {
		t.Fatalf("schema source = %#v", response.SchemaSource)
	}
	if response.InputSchema["type"] != "object" || response.OutputSchema["type"] != "object" {
		t.Fatalf("schemas = input:%#v output:%#v", response.InputSchema, response.OutputSchema)
	}
}

func TestExecCommandReportsSuccessAndFailure(t *testing.T) {
	result, err := execCommand("echo nyan")
	if err != nil {
		t.Fatalf("execCommand(success) error = %v", err)
	}
	if !result.Success || strings.TrimSpace(result.Stdout) != "nyan" || result.ExitCode != 0 {
		t.Fatalf("success result = %#v", result)
	}

	result, err = execCommand("exit 7")
	if err != nil {
		t.Fatalf("execCommand(nonzero exit) error = %v", err)
	}
	if result.Success || result.ExitCode != 7 {
		t.Fatalf("failure result = %#v", result)
	}
}

func hostExecTestCommand(exitCode int) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("echo processing& echo problem 1>&2& exit /b %d", exitCode)
	}
	return fmt.Sprintf("echo processing; echo problem >&2; exit %d", exitCode)
}

func TestNyanHostExecReturnsCommandResults(t *testing.T) {
	for _, exitCode := range []int{0, 1, 7} {
		t.Run(fmt.Sprintf("exit_%d", exitCode), func(t *testing.T) {
			vm := goja.New()
			registerNyanFuncs(vm, nil, nil, nil)
			value, err := vm.RunString(fmt.Sprintf(`nyanHostExec(%q);`, hostExecTestCommand(exitCode)))
			if err != nil {
				t.Fatalf("command result became an exception: %v", err)
			}
			result, ok := value.Export().(map[string]interface{})
			if !ok {
				t.Fatalf("result is not an object: %#v", value.Export())
			}
			if len(result) != 4 || result["success"] != (exitCode == 0) || result["exit_code"] != float64(exitCode) ||
				strings.TrimSpace(result["stdout"].(string)) != "processing" || strings.TrimSpace(result["stderr"].(string)) != "problem" {
				t.Fatalf("unexpected result: %#v", result)
			}
		})
	}
	t.Run("command_not_found", func(t *testing.T) {
		vm := goja.New()
		registerNyanFuncs(vm, nil, nil, nil)
		value, err := vm.RunString(`const result = nyanHostExec("nyanql_missing_command_643acf5e");
result.success === false && result.exit_code !== 0 && result.stderr.length > 0;`)
		if err != nil || !value.ToBoolean() {
			t.Fatalf("missing command result=%v err=%v", value, err)
		}
	})
}

func TestNyanHostExecInvocationErrorsRemainExceptions(t *testing.T) {
	t.Run("missing_argument", func(t *testing.T) {
		vm := goja.New()
		registerNyanFuncs(vm, nil, nil, nil)
		if _, err := vm.RunString(`nyanHostExec();`); err == nil || !strings.Contains(err.Error(), "TypeError: nyanHostExec: command required") {
			t.Fatalf("missing argument error=%v", err)
		}
	})
	t.Run("shell_unavailable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows may find cmd in system directories independently of PATH")
		}
		t.Setenv("PATH", t.TempDir())
		result, err := execCommand("echo test")
		if err == nil || result.Success || result.ExitCode != -1 {
			t.Fatalf("shell launch failure: result=%#v err=%v", result, err)
		}
		vm := goja.New()
		registerNyanFuncs(vm, nil, nil, nil)
		if _, err := vm.RunString(`nyanHostExec("echo test");`); err == nil || !strings.Contains(err.Error(), "failed to exec") {
			t.Fatalf("shell launch failure was not an exception: %v", err)
		}
	})
}

func TestNyanHostExecAPIResultControlsPush(t *testing.T) {
	for _, route := range []string{"http", "nyanCallMe"} {
		for _, test := range []struct {
			name          string
			exitCode      int
			handleFailure bool
		}{
			{"success", 0, false},
			{"failure", 7, false},
			{"handled_failure", 7, true},
		} {
			t.Run(route+"/"+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				oldHub := hub
				hub = NewHub()
				t.Cleanup(func() { hub = oldHub })
				dir := t.TempDir()
				mark := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"), %q);`, filepath.Join(dir, stage))
				}
				body := fmt.Sprintf(`const result = nyanHostExec(%q);`, hostExecTestCommand(test.exitCode)) + mark("after")
				if test.handleFailure {
					body += `({success:true,handled_exit:result.exit_code});`
				} else {
					body += `JSON.stringify(result);`
				}
				setTestSQLFiles(t, map[string]APIConfig{
					"origin": {Script: writeTestScript(t, body), OutCheck: writeTestScript(t, mark("out")+`({success:true,status:200});`), Push: "events"},
					"events": {Script: writeTestScript(t, mark("push")+`({success:true});`)},
				})
				var response map[string]interface{}
				if route == "http" {
					w := httptest.NewRecorder()
					handleRequest(w, httptest.NewRequest(http.MethodGet, "/origin", nil))
					if w.Code != http.StatusOK {
						t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
					}
					response = decodeTestJSONObject(t, w.Body.Bytes())
				} else {
					vm := goja.New()
					registerNyanFuncs(vm, currentAPISnapshot(), nil, nil)
					v, err := vm.RunString(`JSON.stringify(nyanCallMe({api:"origin"}));`)
					if err != nil {
						t.Fatal(err)
					}
					response = decodeTestJSONObject(t, []byte(v.String()))
				}
				wantSuccess := test.exitCode == 0 || test.handleFailure
				if response["success"] != wantSuccess {
					t.Fatalf("response=%#v", response)
				}
				codeKey := "exit_code"
				if test.handleFailure {
					codeKey = "handled_exit"
				}
				if response[codeKey] != float64(test.exitCode) {
					t.Fatalf("exit code lost: %#v", response)
				}
				for stage, want := range map[string]bool{"after": true, "out": true, "push": wantSuccess} {
					_, err := os.Stat(filepath.Join(dir, stage))
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if (err == nil) != want {
						t.Fatalf("stage %s executed=%t want %t", stage, err == nil, want)
					}
				}
			})
		}
	}
}

func TestAdjustPathsResolvesRelativeValues(t *testing.T) {
	baseDir := t.TempDir()
	cfg := Config{
		CertPath:          "cert.pem",
		KeyPath:           "key.pem",
		DatabaseType:      "sqlite",
		DBName:            "data.db",
		JavascriptInclude: []string{"common.js", filepath.Join(baseDir, "absolute.js")},
	}
	adjustPaths(baseDir, &cfg)
	if cfg.CertPath != filepath.Join(baseDir, "cert.pem") || cfg.KeyPath != filepath.Join(baseDir, "key.pem") {
		t.Fatalf("certificate paths = %q, %q", cfg.CertPath, cfg.KeyPath)
	}
	if cfg.DBName != filepath.Join(baseDir, "data.db") {
		t.Fatalf("DBName = %q", cfg.DBName)
	}
	wantIncludes := []string{filepath.Join(baseDir, "common.js"), filepath.Join(baseDir, "absolute.js")}
	if !reflect.DeepEqual(cfg.JavascriptInclude, wantIncludes) {
		t.Fatalf("JavascriptInclude = %#v", cfg.JavascriptInclude)
	}
}

func TestWebSocketMessageTypeLabels(t *testing.T) {
	tests := map[int]string{
		websocket.TextMessage:   "text",
		websocket.BinaryMessage: "binary",
		websocket.CloseMessage:  "close",
		websocket.PingMessage:   "ping",
		websocket.PongMessage:   "pong",
		999:                     "unknown(999)",
	}
	for messageType, want := range tests {
		if got := websocketMessageTypeLabel(messageType); got != want {
			t.Errorf("websocketMessageTypeLabel(%d) = %q, want %q", messageType, got, want)
		}
	}
}

func TestNewAPIConfigSnapshotDeepClonesConfiguredExtensions(t *testing.T) {
	readOnly := true
	destructive := false
	openWorld := false
	timeout, busy := scriptTimeoutDuration(time.Minute), "serviceUnavailable"
	original := APIConfig{
		Type:             apiTypeMCP,
		OAuthRuntime:     &MCPOAuthRuntimeOverride{Timeout: &timeout, BusyResponse: &busy},
		RateLimit:        &HTTPRateLimitConfig{Requests: 50, Window: "1m"},
		MaxConcurrent:    4,
		Runtime:          APIRuntimeConfig{Capabilities: []string{"crypto"}, SQLFiles: []string{"/sql/original.sql"}, Settings: map[string]interface{}{"nested": map[string]interface{}{"value": "original"}, "items": []interface{}{"first"}}},
		ProtocolVersions: []string{mcpProtocolVersion20251125},
		Tools: []MCPToolConfig{{
			Name: "tool",
			API:  "target",
			SecuritySchemes: []MCPSecurityScheme{{
				Type:   "oauth2",
				Scopes: []string{"read"},
			}},
			Annotations: MCPToolAnnotations{ReadOnlyHint: &readOnly, DestructiveHint: &destructive, OpenWorldHint: &openWorld},
		}},
	}
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"server": original}, "", [sha256.Size]byte{})
	job := scheduleJobConfig{runtime: APIRuntimeConfig{Timeout: &timeout}}
	clonedJob := cloneScheduleJobConfig(job)
	timeout, busy = 0, "legacy"
	if got := effectiveMCPOAuthRuntime(snapshot.Definitions["server"]); got.Timeout.value() != time.Minute || got.BusyResponse != "serviceUnavailable" || clonedJob.runtime.Timeout.value() != time.Minute {
		t.Fatal("runtime options were not deep-cloned")
	}

	original.Runtime.Capabilities[0] = "sql"
	original.Runtime.SQLFiles[0] = "/sql/mutated.sql"
	original.Runtime.Settings["nested"].(map[string]interface{})["value"] = "mutated"
	original.Runtime.Settings["items"].([]interface{})[0] = "mutated"
	original.ProtocolVersions[0] = "mutated"
	original.RateLimit.Requests = 999
	original.RateLimit.Window = "24h"
	original.Tools[0].SecuritySchemes[0].Scopes[0] = "write"
	*original.Tools[0].Annotations.ReadOnlyHint = false
	*original.Tools[0].Annotations.DestructiveHint = true
	*original.Tools[0].Annotations.OpenWorldHint = true

	got := snapshot.Definitions["server"]
	if !reflect.DeepEqual(got.Runtime.Capabilities, []string{"crypto"}) || !reflect.DeepEqual(got.Runtime.SQLFiles, []string{"/sql/original.sql"}) || got.Runtime.Settings["nested"].(map[string]interface{})["value"] != "original" || got.Runtime.Settings["items"].([]interface{})[0] != "first" {
		t.Fatalf("snapshot runtime = %#v", got.Runtime)
	}
	if !reflect.DeepEqual(got.ProtocolVersions, []string{mcpProtocolVersion20251125}) || got.Tools[0].SecuritySchemes[0].Scopes[0] != "read" {
		t.Fatalf("snapshot MCP slices = versions:%#v tools:%#v", got.ProtocolVersions, got.Tools)
	}
	if got.RateLimit == original.RateLimit || got.RateLimit.Requests != 50 || got.RateLimit.Window != "1m" || got.MaxConcurrent != 4 {
		t.Fatalf("snapshot MCP limits = rate:%#v maxConcurrent:%d", got.RateLimit, got.MaxConcurrent)
	}
	annotations := got.Tools[0].Annotations
	if annotations.ReadOnlyHint == nil || !*annotations.ReadOnlyHint || annotations.DestructiveHint == nil || *annotations.DestructiveHint || annotations.OpenWorldHint == nil || *annotations.OpenWorldHint {
		t.Fatalf("snapshot annotations = %#v", annotations)
	}
}

func TestLoadAPIConfigRejectsHTTPSettings(t *testing.T) {
	for _, httpSettings := range []string{`{}`, `null`, `{"path":"/hello","methods":["GET"],"access":"basic","responseMode":"raw"}`} {
		t.Run(httpSettings, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "script.js"), `({ok:true});`)
			apiPath := filepath.Join(dir, "api.json")
			writeTestFile(t, apiPath, fmt.Sprintf(`{"endpoint":{"type":"api","script":"script.js","http":%s}}`, httpSettings))
			if _, err := loadAPIConfigFile(apiPath); err == nil || !strings.Contains(err.Error(), `unsupported field "http"`) {
				t.Fatalf("http setting was not rejected: %v", err)
			}
		})
	}
}

func TestHTTPRunsOutputCheck(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	setTestSQLFiles(t, map[string]APIConfig{
		"endpoint": {
			ParamCheck: writeTestScript(t, `nyanAllParams.checked = true; ({success:true,status:200});`),
			Script:     writeTestScript(t, `({checked:nyanAllParams.checked});`),
			OutCheck: writeTestScript(t, `
if (JSON.parse(nyanAllParams.nyan_output.body).checked !== true) throw new Error("paramCheck was skipped");
({success:false,status:409,error:"output rejected"});`),
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/endpoint", nil)
	req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
	unifiedHandler(rec, req)
	if rec.Code != http.StatusConflict || decodeTestJSONObject(t, rec.Body.Bytes())["error"] != "output rejected" {
		t.Fatalf("HTTP skipped checks: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRestrictedRuntimeSQLAllowlistAndNoTransactionGlobal(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	allowedSQL := filepath.Join(dir, "allowed.sql")
	deniedSQL := filepath.Join(dir, "denied.sql")
	writeTestFile(t, allowedSQL, `SELECT 'allowed' AS value`)
	writeTestFile(t, deniedSQL, `SELECT 'denied' AS value`)
	encodedAllowed, err := json.Marshal(allowedSQL)
	if err != nil {
		t.Fatal(err)
	}
	encodedDenied, err := json.Marshal(deniedSQL)
	if err != nil {
		t.Fatal(err)
	}
	runtimeConfig := APIRuntimeConfig{Capabilities: []string{"sql"}, SQLFiles: []string{allowedSQL}}

	allowedScript := writeTestScript(t, fmt.Sprintf(`
const rows = nyanRunSQL(%s, {});
JSON.stringify({transactionType:typeof nyanTx, value:rows[0].value});
`, encodedAllowed))
	result, err := runScriptWithRuntimeWithSnapshot(newAPIConfigSnapshot(nil, "", [sha256.Size]byte{}), []string{allowedScript}, map[string]interface{}{}, runtimeConfig, true)
	if err != nil {
		t.Fatalf("allowed restricted SQL error = %v", err)
	}
	allowedResult := decodeTestJSONObject(t, []byte(result))
	if allowedResult["transactionType"] != "undefined" || allowedResult["value"] != "allowed" {
		t.Fatalf("allowed restricted SQL result = %#v", allowedResult)
	}

	deniedScript := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%s, {});`, encodedDenied))
	if _, err := runScriptWithRuntimeWithSnapshot(newAPIConfigSnapshot(nil, "", [sha256.Size]byte{}), []string{deniedScript}, map[string]interface{}{}, runtimeConfig, true); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("non-allowlisted restricted SQL error = %v", err)
	}
}

func TestNyanSHA256Base64URLArguments(t *testing.T) {
	vm := goja.New()
	registerNyanCryptographicFunctions(vm)
	value, err := vm.RunString(`
(function () {
  try { nyanSHA256Base64URL(); }
  catch (error) {
    return error instanceof TypeError && error.message === "nyanSHA256Base64URL requires a string";
  }
  return false;
})()`)
	if err != nil || !value.ToBoolean() {
		t.Fatalf("missing argument must throw a catchable TypeError: value=%v error=%v", value, err)
	}
	for _, tc := range []struct{ argument, want string }{
		{`""`, "47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU"},
		{`"abc"`, "ungWv48Bz-pBQUDeXa4iI7ADYaOWF3qctBD_YfIAFa0"},
		{`undefined`, "6wRdeNJzEHNIsDAMAdKbdVLWIqu8b6-Bs-xVNZqplQw"},
		{`null`, "dCNOmK_nSY-12vHzasLXiswzlGT5UHA7jAGYkvmCuQs"},
		{`"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"`, "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"},
		{`"abc", "ignored"`, "ungWv48Bz-pBQUDeXa4iI7ADYaOWF3qctBD_YfIAFa0"},
	} {
		t.Run(tc.argument, func(t *testing.T) {
			value, err := vm.RunString("nyanSHA256Base64URL(" + tc.argument + ")")
			if err != nil || value.String() != tc.want {
				t.Fatalf("hash=%v error=%v, want %q", value, err, tc.want)
			}
		})
	}
}

func TestGenericCryptographicPrimitives(t *testing.T) {
	first, err := secureRandomBase64URL(32)
	if err != nil {
		t.Fatalf("secureRandomBase64URL() error = %v", err)
	}
	second, err := secureRandomBase64URL(32)
	if err != nil {
		t.Fatalf("secureRandomBase64URL() second error = %v", err)
	}
	if first == second || strings.Contains(first, "=") {
		t.Fatalf("random values are not unique raw base64url values: first=%q second=%q", first, second)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(first)
	if err != nil || len(decoded) != 32 {
		t.Fatalf("random value decode = %d bytes, error=%v, value=%q", len(decoded), err, first)
	}
	for _, size := range []int{-1, 0, 1025} {
		if _, err := secureRandomBase64URL(size); err == nil {
			t.Fatalf("secureRandomBase64URL(%d) error = nil", size)
		}
	}

	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	const challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := sha256Base64URL(verifier); got != challenge {
		t.Fatalf("sha256Base64URL(PKCE verifier) = %q, want %q", got, challenge)
	}
	if !timingSafeStringEqual("same", "same") || timingSafeStringEqual("same", "different") || timingSafeStringEqual("a", "a\x00") {
		t.Fatal("timingSafeStringEqual() returned an unexpected result")
	}

	encoded, err := hashPasswordArgon2ID("correct horse battery staple")
	if err != nil {
		t.Fatalf("hashPasswordArgon2ID() error = %v", err)
	}
	if !strings.HasPrefix(encoded, "$argon2id$v=") {
		t.Fatalf("password hash = %q, want Argon2id PHC string", encoded)
	}
	valid, err := verifyPasswordArgon2ID("correct horse battery staple", encoded)
	if err != nil || !valid {
		t.Fatalf("verifyPasswordArgon2ID(correct) = %t, error=%v", valid, err)
	}
	valid, err = verifyPasswordArgon2ID("wrong", encoded)
	if err != nil || valid {
		t.Fatalf("verifyPasswordArgon2ID(wrong) = %t, error=%v", valid, err)
	}
	if valid, err := verifyPasswordArgon2ID("password", "not-a-phc-string"); err == nil || valid {
		t.Fatalf("verifyPasswordArgon2ID(malformed) = %t, error=%v", valid, err)
	}
}

func TestRandomBase64URLJavaScriptArguments(t *testing.T) {
	for _, function := range []string{"nyanRandomBase64URL", "nyanCrypto.randomBase64URL"} {
		t.Run(function, func(t *testing.T) {
			for _, size := range []int{1, 15, 16, 32, 128, 129, 256, 1024} {
				t.Run(fmt.Sprintf("size=%d", size), func(t *testing.T) {
					vm := goja.New()
					registerNyanCryptographicFunctions(vm)
					value, err := vm.RunString(fmt.Sprintf("%s(%d)", function, size))
					if err != nil {
						t.Fatal(err)
					}
					encoded, ok := value.Export().(string)
					if !ok {
						t.Fatalf("result is not a string: %#v", value.Export())
					}
					decoded, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
					if err != nil || len(decoded) != size || len(encoded) != base64.RawURLEncoding.EncodedLen(size) || strings.ContainsAny(encoded, "=+/\r\n") {
						t.Fatalf("unexpected Base64URL: %q, decoded size=%d, error=%v", encoded, len(decoded), err)
					}
				})
			}
			for _, argument := range []string{"0", "-1", "1025", "undefined", "null"} {
				t.Run("invalid="+argument, func(t *testing.T) {
					vm := goja.New()
					registerNyanCryptographicFunctions(vm)
					value, err := vm.RunString(fmt.Sprintf(`
try { %s(%s); false; }
catch (error) { String(error).includes("between 1 and 1024"); }
`, function, argument))
					if err != nil || !value.ToBoolean() {
						t.Fatalf("expected catchable range exception, value=%v, error=%v", value, err)
					}
				})
			}
		})
	}
	t.Run("default", func(t *testing.T) {
		vm := goja.New()
		registerNyanCryptographicFunctions(vm)
		value, err := vm.RunString("nyanRandomBase64URL()")
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(value.String())
		if err != nil || len(decoded) != 32 || len(value.String()) != 43 {
			t.Fatalf("default result=%q, decoded size=%d, error=%v", value.String(), len(decoded), err)
		}
	})
	for _, arguments := range []string{"", "32, 64"} {
		t.Run("crypto_argument_count="+arguments, func(t *testing.T) {
			vm := goja.New()
			registerNyanCryptographicFunctions(vm)
			_, err := vm.RunString("nyanCrypto.randomBase64URL(" + arguments + ")")
			if err == nil || !strings.Contains(err.Error(), "requires exactly 1 argument") {
				t.Fatalf("expected argument count exception, error=%v", err)
			}
		})
	}
}

func TestMCPInitialize(t *testing.T) {
	oldConfig := config
	config.Name = "NyanQL Test"
	config.Version = "v-test"
	t.Cleanup(func() { config = oldConfig })
	serverConfig := APIConfig{
		Type:             apiTypeMCP,
		Path:             "/mcp",
		ProtocolVersions: []string{mcpProtocolVersion20251125},
		Resource:         "http://localhost/mcp",
		Instructions:     "Test instructions",
	}
	rec := performTestMCPRequest(t, newAPIConfigSnapshot(nil, "", [sha256.Size]byte{}), serverConfig, `{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("MCP-Protocol-Version") != mcpProtocolVersion20251125 || rec.Header().Get("MCP-Session-Id") != "" {
		t.Fatalf("MCP headers = %#v", rec.Header())
	}
	response := decodeTestJSONObject(t, rec.Body.Bytes())
	if response["jsonrpc"] != "2.0" || response["id"] != float64(7) {
		t.Fatalf("JSON-RPC response = %#v", response)
	}
	result := response["result"].(map[string]interface{})
	if result["protocolVersion"] != mcpProtocolVersion20251125 || result["instructions"] != "Test instructions" {
		t.Fatalf("initialize result = %#v", result)
	}
	serverInfo := result["serverInfo"].(map[string]interface{})
	if serverInfo["name"] != "NyanQL Test" || serverInfo["version"] != "v-test" {
		t.Fatalf("serverInfo = %#v", serverInfo)
	}
	toolsCapability := result["capabilities"].(map[string]interface{})["tools"].(map[string]interface{})
	if toolsCapability["listChanged"] != false {
		t.Fatalf("tools capability = %#v", toolsCapability)
	}
}

func TestMCPProtocolVersionNegotiation(t *testing.T) {
	serverConfig := APIConfig{
		Type: apiTypeMCP,
		Path: "/mcp",
		ProtocolVersions: []string{
			mcpProtocolVersion20251125,
			mcpProtocolVersion20250618,
		},
		Resource: "http://localhost/mcp",
	}
	snapshot := newAPIConfigSnapshot(nil, "", [sha256.Size]byte{})

	initialize := performTestMCPRequestWithProtocol(
		t,
		snapshot,
		serverConfig,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"chatgpt","version":"1"}}}`,
		"",
		mcpProtocolVersion20250618,
	)
	if initialize.Code != http.StatusOK {
		t.Fatalf("2025-06-18 initialize status = %d; body=%s", initialize.Code, initialize.Body.String())
	}
	if got := initialize.Header().Get("MCP-Protocol-Version"); got != mcpProtocolVersion20250618 {
		t.Fatalf("2025-06-18 initialize response header = %q", got)
	}
	initializeResult := decodeTestJSONObject(t, initialize.Body.Bytes())["result"].(map[string]interface{})
	if got := initializeResult["protocolVersion"]; got != mcpProtocolVersion20250618 {
		t.Fatalf("2025-06-18 initialize result protocolVersion = %#v", got)
	}

	toolsList := performTestMCPRequestWithProtocol(
		t,
		snapshot,
		serverConfig,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		"",
		mcpProtocolVersion20250618,
	)
	if toolsList.Code != http.StatusOK {
		t.Fatalf("2025-06-18 tools/list status = %d; body=%s", toolsList.Code, toolsList.Body.String())
	}
	if got := toolsList.Header().Get("MCP-Protocol-Version"); got != mcpProtocolVersion20250618 {
		t.Fatalf("2025-06-18 tools/list response header = %q", got)
	}

	unsupportedInitialize := performTestMCPRequestWithProtocol(
		t,
		snapshot,
		serverConfig,
		`{"jsonrpc":"2.0","id":3,"method":"initialize","params":{"protocolVersion":"2099-01-01","capabilities":{},"clientInfo":{"name":"future-client","version":"1"}}}`,
		"",
		"2099-01-01",
	)
	if unsupportedInitialize.Code != http.StatusOK {
		t.Fatalf("unsupported initialize status = %d; body=%s", unsupportedInitialize.Code, unsupportedInitialize.Body.String())
	}
	unsupportedResult := decodeTestJSONObject(t, unsupportedInitialize.Body.Bytes())["result"].(map[string]interface{})
	if got := unsupportedResult["protocolVersion"]; got != mcpProtocolVersion20251125 {
		t.Fatalf("unsupported initialize negotiated protocolVersion = %#v", got)
	}

	unsupportedSubsequent := performTestMCPRequestWithProtocol(
		t,
		snapshot,
		serverConfig,
		`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{}}`,
		"",
		"2099-01-01",
	)
	if unsupportedSubsequent.Code != http.StatusBadRequest {
		t.Fatalf("unsupported subsequent protocol status = %d; body=%s", unsupportedSubsequent.Code, unsupportedSubsequent.Body.String())
	}

	missingSubsequent := performTestMCPRequestWithProtocol(
		t,
		snapshot,
		serverConfig,
		`{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{}}`,
		"",
		"",
	)
	if missingSubsequent.Code != http.StatusBadRequest {
		t.Fatalf("missing subsequent protocol status = %d; body=%s", missingSubsequent.Code, missingSubsequent.Body.String())
	}
}

func TestMCPConcurrencyLimiter(t *testing.T) {
	mcpConcurrencyLimiters.Lock()
	oldLimiters := mcpConcurrencyLimiters.Limiters
	mcpConcurrencyLimiters.Limiters = make(map[string]chan struct{})
	mcpConcurrencyLimiters.Unlock()
	t.Cleanup(func() {
		mcpConcurrencyLimiters.Lock()
		mcpConcurrencyLimiters.Limiters = oldLimiters
		mcpConcurrencyLimiters.Unlock()
	})

	releaseFirst, acquired := acquireMCPExecutionSlot("server", 1)
	if !acquired {
		t.Fatal("first MCP execution slot was not acquired")
	}
	if release, acquired := acquireMCPExecutionSlot("server", 1); acquired {
		release()
		t.Fatal("MCP execution exceeded maxConcurrent")
	}
	releaseOther, acquired := acquireMCPExecutionSlot("other-server", 1)
	if !acquired {
		t.Fatal("different MCP server incorrectly shared concurrency slots")
	}
	releaseOther()
	releaseFirst()
	releaseAgain, acquired := acquireMCPExecutionSlot("server", 1)
	if !acquired {
		t.Fatal("released MCP execution slot was not reusable")
	}
	releaseAgain()
}

func TestMCPToolsListUsesAllowlistSchemasAndMetadata(t *testing.T) {
	t.Skip("旧MCP Tool object形式は廃止済み")
	dir := t.TempDir()
	paramCheck := filepath.Join(dir, "param_check.js")
	outCheck := filepath.Join(dir, "out_check.js")
	writeTestFile(t, paramCheck, `
const nyanInputSchema = {
  type: "object",
  properties: {id: {type: "integer"}},
  required: ["id"],
  additionalProperties: false
};
({success:true,status:200,error:null});
`)
	writeTestFile(t, outCheck, `
const nyanOutputSchema = {
  type: "object",
  properties: {success: {type: "boolean"}},
  required: ["success"]
};
({success:true,status:200,error:null});
`)
	readOnly := true
	destructive := false
	openWorld := false
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"listed": {ParamCheck: paramCheck, OutCheck: outCheck, Description: "Fallback description"},
		"hidden": {Description: "Must not be exposed"},
	}, "", [sha256.Size]byte{})
	serverConfig := APIConfig{Tools: []MCPToolConfig{{
		Name:  "get_stamp",
		API:   "listed",
		Title: "Get stamp",
		SecuritySchemes: []MCPSecurityScheme{{
			Type:   "oauth2",
			Scopes: []string{"stamps:read"},
		}},
		Annotations: MCPToolAnnotations{ReadOnlyHint: &readOnly, DestructiveHint: &destructive, OpenWorldHint: &openWorld},
	}}}
	rec := performTestMCPRequest(t, snapshot, serverConfig, `{"jsonrpc":"2.0","id":"list-1","method":"tools/list","params":{}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	response := decodeTestJSONObject(t, rec.Body.Bytes())
	result := response["result"].(map[string]interface{})
	tools := result["tools"].([]interface{})
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want one allowlisted tool", tools)
	}
	tool := tools[0].(map[string]interface{})
	if tool["name"] != "get_stamp" || tool["title"] != "Get stamp" || tool["description"] != "Fallback description" {
		t.Fatalf("tool identity = %#v", tool)
	}
	input := tool["inputSchema"].(map[string]interface{})
	if !reflect.DeepEqual(input["required"], []interface{}{"id"}) || input["additionalProperties"] != false {
		t.Fatalf("input schema = %#v", input)
	}
	if _, ok := tool["outputSchema"].(map[string]interface{}); !ok {
		t.Fatalf("output schema = %#v", tool["outputSchema"])
	}
	annotations := tool["annotations"].(map[string]interface{})
	if annotations["readOnlyHint"] != true || annotations["destructiveHint"] != false || annotations["openWorldHint"] != false {
		t.Fatalf("annotations = %#v", annotations)
	}
	security := tool["securitySchemes"].([]interface{})
	if len(security) != 1 || security[0].(map[string]interface{})["type"] != "oauth2" {
		t.Fatalf("securitySchemes = %#v", security)
	}
	metaSecurity := tool["_meta"].(map[string]interface{})["securitySchemes"].([]interface{})
	if !reflect.DeepEqual(security, metaSecurity) {
		t.Fatalf("top-level and _meta securitySchemes differ: %#v / %#v", security, metaSecurity)
	}
}

func TestNyan8CompatibleMCPConfigurationAndRouting(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "tool.js"), `JSON.stringify({success:true,status:200,result:{value:nyanAllParams.value}});`)
	writeTestFile(t, filepath.Join(dir, "input.js"), `const nyanInputSchema={type:"object",properties:{value:{type:"string"}},required:["value"],additionalProperties:false}; ({success:true,status:200});`)
	writeTestFile(t, filepath.Join(dir, "oauth.js"), `JSON.stringify({status:200,headers:{"Content-Type":"application/json"},body:{ok:true}});`)
	apiPath := filepath.Join(dir, "api.json")
	writeTestFile(t, apiPath, `{
  "shared_tool":{"type":"api","script":"tool.js","paramCheck":"input.js","title":"Shared Tool","description":"共通Tool","securitySchemes":[{"type":"oauth2","scopes":["example:read"]}],"annotations":{"readOnlyHint":true}},
  ".well-known/oauth-authorization-server":{"type":"api"},
  ".well-known/oauth-protected-resource/http_mcp":{"type":"api"},
  "oauth/authorize":{"type":"api","script":"oauth.js"},
  "oauth/token":{"type":"api","script":"oauth.js"},
  "oauth/register":{"type":"api","script":"oauth.js"},
  "oauth/verify_access":{"type":"api","script":"oauth.js","scopes":["example:read"]},
  "http_mcp":{"type":"mcp","transport":"streamable_http","allowedOrigins":["https://chatgpt.com"],"redirectURIAllowedPrefixes":["https://chatgpt.com/connector/oauth/"],"oauth":{"authorizationServerMetadata":".well-known/oauth-authorization-server","protectedResourceMetadata":".well-known/oauth-protected-resource/http_mcp","authorize":"oauth/authorize","token":"oauth/token","register":"oauth/register","verifyAccess":"oauth/verify_access"},"tools":["shared_tool"]},
  "local_mcp":{"type":"mcp","transport":"stdio","tools":["shared_tool"]}
}`)
	loaded, err := loadAPIConfigFile(apiPath)
	if err != nil {
		t.Fatalf("load new MCP format: %v", err)
	}
	if got := loaded.Snapshot.Definitions["http_mcp"]; got.Transport != "streamable_http" || got.Tools[0].API != "shared_tool" || len(got.ProtocolVersions) != 2 {
		t.Fatalf("HTTP MCP = %#v", got)
	}
	if _, got, err := selectMCPStdioServer(loaded.Snapshot, "local_mcp"); err != nil || got.Transport != "stdio" {
		t.Fatalf("select stdio MCP: %#v, %v", got, err)
	}

	req := httptest.NewRequest(http.MethodPost, "https://service.example/http_mcp", nil)
	if name, _, ok := findMCPServerForRequestInSnapshot(loaded.Snapshot, req); !ok || name != "http_mcp" {
		t.Fatalf("canonical route = %q, %t", name, ok)
	}
	queryReq := httptest.NewRequest(http.MethodPost, "https://service.example/?api=http_mcp", nil)
	if name, _, ok := findMCPServerForRequestInSnapshot(loaded.Snapshot, queryReq); !ok || name != "http_mcp" {
		t.Fatalf("query route = %q, %t", name, ok)
	}
	stdioReq := httptest.NewRequest(http.MethodPost, "https://service.example/local_mcp", nil)
	if _, _, ok := findMCPServerForRequestInSnapshot(loaded.Snapshot, stdioReq); ok {
		t.Fatal("stdio MCP was exposed over HTTP")
	}

	tool, err := buildMCPToolDefinition(loaded.Snapshot, loaded.Snapshot.Definitions["http_mcp"].Tools[0])
	if err != nil {
		t.Fatal(err)
	}
	if tool["name"] != "shared_tool" || tool["title"] != "Shared Tool" || tool["description"] != "共通Tool" {
		t.Fatalf("dynamic Tool = %#v", tool)
	}
}

func TestNyan8CompatibleMCPRejectsLegacyAndInvalidTransportFormats(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "tool.js"), `JSON.stringify({success:true,status:200,result:{}});`)
	for name, data := range map[string]string{
		"legacy path":       `{"tool":{"type":"api","script":"tool.js"},"m":{"type":"mcp","path":"/m","transport":"stdio","tools":["tool"]}}`,
		"legacy transports": `{"tool":{"type":"api","script":"tool.js"},"m":{"type":"mcp","transports":["stdio"],"tools":["tool"]}}`,
		"missing transport": `{"tool":{"type":"api","script":"tool.js"},"m":{"type":"mcp","tools":["tool"]}}`,
		"tool object":       `{"tool":{"type":"api","script":"tool.js"},"m":{"type":"mcp","transport":"stdio","tools":[{"name":"tool","api":"tool"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "_")+".json")
			writeTestFile(t, path, data)
			if _, err := loadAPIConfigFile(path); err == nil {
				t.Fatalf("legacy/invalid format was accepted: %s", data)
			}
		})
	}
}

func TestMCPConfigRejectsRemovedAdminUser(t *testing.T) {
	for _, value := range []string{`"oauth/admin/users"`, `""`, `null`, `{}`, `[]`, `true`, `1`} {
		t.Run(value, func(t *testing.T) {
			data := []byte(`{"mcp":{"type":"mcp","oauth":{"adminUser":` + value + `}}}`)
			path := filepath.Join(t.TempDir(), "api.json")
			writeTestFile(t, path, string(data))
			_, err := loadAPIConfigFile(path)
			if err == nil || !strings.Contains(err.Error(), `unsupported field "adminUser"`) {
				t.Fatalf("removed OAuth setting must be rejected: %v", err)
			}
		})
	}
}

func TestOAuthAdministrationRoutesRemoved(t *testing.T) {
	definitions, server, _, stages := newOAuthChecksFixture(t)
	definitions["mcp"] = server
	setTestSQLFiles(t, definitions)
	for _, target := range []string{"/oauth/admin/users", "/?api=oauth/admin/users", "/admin", "/?api=admin"} {
		req := httptest.NewRequest(http.MethodPost, "https://service.example"+target, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
		rec := httptest.NewRecorder()
		unifiedHandler(rec, req)
		if rec.Code != http.StatusNotFound || stages() != "" {
			t.Fatalf("removed route %s: status=%d stages=%q body=%s", target, rec.Code, stages(), rec.Body.String())
		}
	}
}

func TestApplicationManagedUserAPI(t *testing.T) {
	for _, route := range []string{"http", "root", "websocket", "nyanCallMe"} {
		for _, session := range []string{"", "member-session", "manager-session"} {
			t.Run(route+"/"+session, func(t *testing.T) {
				definitions, server, mark, stages := newOAuthChecksFixture(t)
				if _, err := db.Exec(`CREATE TABLE app_sessions (token TEXT PRIMARY KEY, role TEXT);
INSERT INTO app_sessions VALUES ('member-session', 'member'), ('manager-session', 'manager');`); err != nil {
					t.Fatal(err)
				}
				lookup := filepath.Join(t.TempDir(), "session.sql")
				writeTestFile(t, lookup, `SELECT role FROM app_sessions WHERE token = /*token*/'';`)
				definitions["mcp"] = server
				definitions["oauth/admin/users"] = APIConfig{
					ParamCheck: writeTestScript(t, mark("input")+fmt.Sprintf(`
const rows = nyanRunSQL(%q, {token:nyanRequest.cookies.session || ""}) || [];
const allowed = rows.length === 1 && rows[0].role === "manager";
({success:allowed,status:allowed ? 200 : 403});`, lookup)),
					Script:   writeTestScript(t, mark("body")+`({success:true,status:201,result:{username:nyanAllParams.username}});`),
					OutCheck: writeTestScript(t, mark("output")+`({success:true,status:200});`),
				}
				definitions["forward"] = APIConfig{Script: writeTestScript(t, `nyanCallMe({api:"oauth/admin/users",username:nyanAllParams.username,admin:true,role:"manager"});`)}
				setTestSQLFiles(t, definitions)
				target := "/oauth/admin/users"
				if route == "root" {
					target = "/?api=oauth/admin/users"
				} else if route == "nyanCallMe" {
					target = "/forward"
				}
				const body = `{"api":"oauth/admin/users","username":"new-user","admin":true,"role":"manager"}`
				req := httptest.NewRequest(http.MethodPost, "https://service.example"+target, strings.NewReader(body))
				req.RemoteAddr = "192.0.2.10:1234"
				req.Header.Set("Content-Type", "application/json")
				req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
				if session != "" {
					req.AddCookie(&http.Cookie{Name: "session", Value: session})
				}
				var response map[string]interface{}
				wantStatus, wantStages := http.StatusForbidden, "input"
				if session == "manager-session" {
					wantStatus, wantStages = http.StatusCreated, "input,body,output"
				}
				if route == "websocket" {
					response = decodeTestJSONObject(t, executeWebSocketAPIMessage(req, []byte(body)))
				} else {
					rec := httptest.NewRecorder()
					unifiedHandler(rec, req)
					if rec.Code != wantStatus {
						t.Fatalf("HTTP status=%d want=%d body=%s", rec.Code, wantStatus, rec.Body.String())
					}
					response = decodeTestJSONObject(t, rec.Body.Bytes())
				}
				if response["status"] != float64(wantStatus) || stages() != wantStages {
					t.Fatalf("response=%v stages=%q want=%q", response, stages(), wantStages)
				}
				if session == "manager-session" && response["result"].(map[string]interface{})["username"] != "new-user" {
					t.Fatalf("normal API request/response contract changed: %v", response)
				}
			})
		}
	}
}

func TestNyan8CompatibleMCPStdioLifecycleAndPrincipal(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "tool.js")
	writeTestFile(t, script, `JSON.stringify({success:true,status:200,result:{value:nyanAllParams.value,transport:nyanAllParams.mcp_principal.transport,spoofed:nyanAllParams.mcp_principal.username}});`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"tool": {Type: apiTypeAPI, Script: script, Title: "Tool"}}, "", [sha256.Size]byte{})
	server := APIConfig{Type: apiTypeMCP, Transport: "stdio", ProtocolVersions: []string{mcpProtocolVersion20251125, mcpProtocolVersion20250618}, Tools: []MCPToolConfig{{Name: "tool", API: "tool"}}}
	input := strings.NewReader("" +
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tool","arguments":{"value":"ok","mcp_principal":{"username":"attacker"}}}}` + "\n")
	var output bytes.Buffer
	if err := serveMCPStdio(input, &output, snapshot, "local_mcp", server); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("stdio responses = %d; %s", len(lines), output.String())
	}
	last := decodeTestJSONObject(t, []byte(lines[2]))
	structured := last["result"].(map[string]interface{})["structuredContent"].(map[string]interface{})["result"].(map[string]interface{})
	if structured["transport"] != "stdio" || structured["spoofed"] != "local-process" {
		t.Fatalf("stdio principal = %#v", structured)
	}
}

func TestNyan8CompatibleMCPDynamicOAuthMetadata(t *testing.T) {
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"auth_meta": {Type: apiTypeAPI}, "resource_meta": {Type: apiTypeAPI}, "authorize": {Type: apiTypeAPI}, "token": {Type: apiTypeAPI}, "register": {Type: apiTypeAPI},
		"verify": {Type: apiTypeAPI, Scopes: []string{"example:read"}},
	}, "", [sha256.Size]byte{})
	server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", AllowedOrigins: []string{"https://chatgpt.com"}, OAuth: MCPOAuthConfig{AuthorizationServerMetadata: "auth_meta", ProtectedResourceMetadata: "resource_meta", Authorize: "authorize", Token: "token", Register: "register", VerifyAccess: "verify"}}
	req := httptest.NewRequest(http.MethodGet, "https://service.example/auth_meta", nil)
	rec := httptest.NewRecorder()
	handleMCPOAuthHTTPRequest(snapshot, rec, req, "mcp_server", server, "auth_meta", "authorizationServerMetadata")
	if rec.Code != http.StatusOK {
		t.Fatalf("metadata status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeTestJSONObject(t, rec.Body.Bytes())
	if body["issuer"] != "https://service.example" || body["authorization_endpoint"] != "https://service.example/authorize" || body["token_endpoint"] != "https://service.example/token" {
		t.Fatalf("dynamic metadata = %#v", body)
	}
}

func TestMCPHTTPToolCallWithoutHTTPMode(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "tool.js"), `({value:nyanAllParams.value});`)
	apiPath := filepath.Join(dir, "api.json")
	writeTestFile(t, apiPath, `{
  "tool":{"type":"api","script":"tool.js"},
  "mcp":{"type":"mcp","transport":"streamable_http","allowedOrigins":["https://client.example"],"tools":["tool"]}
}`)
	loaded := loadTestAPIConfig(t, apiPath)
	setTestAPISnapshot(t, loaded.Snapshot)
	req := httptest.NewRequest(http.MethodPost, "https://service.example/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":{"value":"ok"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
	rec := httptest.NewRecorder()
	unifiedHandler(rec, req)
	response := decodeTestJSONObject(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || response["error"] != nil {
		t.Fatalf("MCP tool call status=%d body=%s", rec.Code, rec.Body.String())
	}
	result := response["result"].(map[string]interface{})
	if result["isError"] == true || result["structuredContent"].(map[string]interface{})["value"] != "ok" {
		t.Fatalf("MCP tool result=%#v", result)
	}
}

func TestMCPCheckOnlyAcrossTransports(t *testing.T) {
	for _, referenced := range []bool{false, true} {
		for _, transport := range []string{"streamable_http", "stdio"} {
			for _, test := range []struct {
				name, arguments, check         string
				wantError, wantCheck, wantBody bool
			}{
				{name: "check_only", arguments: `{"id":1,"nyan_mode":"checkOnly"}`, wantCheck: true},
				{name: "normal", arguments: `{"id":1}`, wantCheck: true, wantBody: true},
				{name: "rejected", arguments: `{"id":1,"nyan_mode":"checkOnly"}`, check: `({success:false,status:403,error:"denied"});`, wantCheck: true, wantError: true},
				{name: "exception", arguments: `{"id":1,"nyan_mode":"checkOnly"}`, check: `throw new Error("check failed");`, wantCheck: true, wantError: true},
				{name: "invalid_type", arguments: `{"id":"1","nyan_mode":"checkOnly"}`, wantError: true},
				{name: "missing_required", arguments: `{"nyan_mode":"checkOnly"}`, wantError: true},
				{name: "unknown_property", arguments: `{"id":1,"extra":true,"nyan_mode":"checkOnly"}`, wantError: true},
				{name: "unknown_mode", arguments: `{"id":1,"nyan_mode":"checkOnyl"}`, wantError: true},
				{name: "null_mode", arguments: `{"id":1,"nyan_mode":null}`, wantError: true},
				{name: "array_mode", arguments: `{"id":1,"nyan_mode":["checkOnly"]}`, wantError: true},
				{name: "empty_mode", arguments: `{"id":1,"nyan_mode":""}`, wantCheck: true, wantBody: true},
			} {
				t.Run(fmt.Sprintf("referenced_%t/%s/%s", referenced, transport, test.name), func(t *testing.T) {
					resetJavascriptInclude(t)
					setTestSQLiteDB(t)
					oldHub := hub
					hub = NewHub()
					t.Cleanup(func() { hub = oldHub })
					dir := t.TempDir()
					mark := func(stage string) string {
						return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"), %q);`, filepath.Join(dir, stage))
					}
					const allow = `({success:true,status:200,result:{checked:true}});`
					check := test.check
					if check == "" {
						check = allow
					}
					schema := ` {type:"object",properties:{id:{type:"integer"}},required:["id"],additionalProperties:false}`
					if referenced {
						schema = `{type:"object",$ref:"#/$defs/Input",$defs:{Input:{$dynamicAnchor:"Input",type:"object",properties:{id:{type:"integer"}},required:["id"],additionalProperties:false}}}`
					}
					input := writeTestScript(t, `const nyanInputSchema=`+schema+`;`+mark("param")+check)
					snapshot := newAPIConfigSnapshot(map[string]APIConfig{
						"tool":   {ParamCheck: input, Script: writeTestScript(t, mark("body")+`({success:true,status:200,result:{executed:true}});`), OutCheck: writeTestScript(t, mark("out")+allow), Push: "events"},
						"events": {ParamCheck: writeTestScript(t, mark("push_param")+allow), Script: writeTestScript(t, mark("push_body")+allow), OutCheck: writeTestScript(t, mark("push_out")+allow)},
					}, "", [sha256.Size]byte{})
					server := APIConfig{Type: apiTypeMCP, Transport: transport, ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "tool"}}}
					call := func(message string) map[string]interface{} {
						t.Helper()
						if transport == "stdio" {
							state := mcpStdioReady
							response, reply := handleMCPStdioMessage(snapshot, "test_mcp", server, &state, []byte(message))
							if !reply {
								t.Fatal("stdio did not reply")
							}
							return response
						}
						rec := performTestMCPRequest(t, snapshot, server, message, "")
						if rec.Code != http.StatusOK {
							t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
						}
						return decodeTestJSONObject(t, rec.Body.Bytes())
					}
					listed := call(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
					encoded, err := json.Marshal(listed)
					if err != nil {
						t.Fatal(err)
					}
					listed = decodeTestJSONObject(t, encoded)
					published := listed["result"].(map[string]interface{})["tools"].([]interface{})[0].(map[string]interface{})["inputSchema"].(map[string]interface{})
					arguments := decodeTestJSONObject(t, []byte(test.arguments))
					// Client-visible schema and execution must agree on the control
					// parameter without weakening required/type/additionalProperties.
					wantSchemaError := !test.wantCheck
					if err := validateJSONSchemaValue(published, arguments); (err != nil) != wantSchemaError {
						t.Fatalf("published schema validation=%v, want error=%v", err, wantSchemaError)
					}
					response := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tool","arguments":` + test.arguments + `}}`)
					if response["error"] != nil {
						t.Fatalf("protocol error: %#v", response)
					}
					result := response["result"].(map[string]interface{})
					if (result["isError"] == true) != test.wantError {
						t.Fatalf("result=%#v, want error=%v", result, test.wantError)
					}
					if !test.wantError {
						want := `{"success":true,"status":200,"result":{"checked":true}}`
						if test.wantBody {
							want = `{"success":true,"status":200,"result":{"executed":true}}`
						}
						if !reflect.DeepEqual(result["structuredContent"], decodeTestJSONObject(t, []byte(want))) {
							t.Fatalf("wrong result: %#v", result)
						}
					}
					for _, stage := range []string{"param", "body", "out", "push_param", "push_body", "push_out"} {
						_, err := os.Stat(filepath.Join(dir, stage))
						if err != nil && !os.IsNotExist(err) {
							t.Fatal(err)
						}
						want := test.wantBody || stage == "param" && test.wantCheck
						if (err == nil) != want {
							t.Errorf("%s executed=%v, want %v", stage, err == nil, want)
						}
					}
				})
			}
		}
	}
}

func TestMCPValidatesResultBeforePush(t *testing.T) {
	for _, transport := range []string{"streamable_http", "stdio"} {
		for _, test := range []struct {
			name, body, wantError, requestID string
		}{
			{name: "plain_text", body: "not JSON", wantError: "Tool returned invalid JSON"},
			{name: "empty", wantError: "Tool returned invalid JSON"},
			{name: "incomplete_object", body: `{"result":`, wantError: "Tool returned invalid JSON"},
			{name: "trailing_data", body: `{} {}`, wantError: "Tool returned invalid JSON"},
			{name: "object", body: `{"success":true,"result":"ok"}`},
			{name: "array", body: `[1,"ok"]`},
			{name: "number", body: `123`},
			{name: "boolean", body: `true`},
			{name: "null", body: `null`},
			{name: "json_string", body: `"ok"`},
			{name: "oversized", body: `"` + strings.Repeat("x", maxConfiguredHTTPResponseBytes/2) + `"`, wantError: "Tool result is too large"},
			{name: "escaped_object_within_limit", body: `{"result":"` + strings.Repeat(`\"`, 600000) + `"}`},
			{name: "escaped_object_oversized_response", body: `{"result":"` + strings.Repeat(`\"`, 800000) + `"}`, wantError: "Tool response is too large"},
			{name: "html_escape_oversized_response", body: `{"result":"` + strings.Repeat(`<`, 400000) + `"}`, wantError: "Tool response is too large"},
			// With id:1 this envelope is exactly 4 MiB (6 bytes per quote
			// across both result fields, plus 124 bytes of JSON framing).
			{name: "response_at_limit", body: `{"result":"` + strings.Repeat(`\"`, 699030) + `"}`},
			{name: "request_id_exceeds_limit", body: `{"result":"` + strings.Repeat(`\"`, 699030) + `"}`, requestID: `"long-id"`, wantError: "Tool response is too large"},
		} {
			t.Run(transport+"/"+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				oldHub := hub
				hub = NewHub()
				t.Cleanup(func() { hub = oldHub })
				dir := t.TempDir()
				mark := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"), %q);`, filepath.Join(dir, stage))
				}
				const allow = `({success:true,status:200});`
				snapshot := newAPIConfigSnapshot(map[string]APIConfig{
					"tool": {
						Script:   writeTestScript(t, mark("body")+fmt.Sprintf(`%q;`, test.body)),
						OutCheck: writeTestScript(t, mark("out")+allow),
						Push:     "events",
					},
					"events": {
						ParamCheck: writeTestScript(t, mark("push_param")+allow),
						Script:     writeTestScript(t, mark("push_body")+allow),
						OutCheck:   writeTestScript(t, mark("push_out")+allow),
					},
				}, "", [sha256.Size]byte{})
				server := APIConfig{Type: apiTypeMCP, Transport: transport, ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "tool"}}}
				requestID := test.requestID
				if requestID == "" {
					requestID = "1"
				}
				message := `{"jsonrpc":"2.0","id":` + requestID + `,"method":"tools/call","params":{"name":"tool","arguments":{}}}`
				var response map[string]interface{}
				if transport == "stdio" {
					state := mcpStdioReady
					var reply bool
					response, reply = handleMCPStdioMessage(snapshot, "test_mcp", server, &state, []byte(message))
					if !reply {
						t.Fatal("stdio did not reply")
					}
				} else {
					rec := performTestMCPRequest(t, snapshot, server, message, "")
					if rec.Code != http.StatusOK {
						t.Fatalf("HTTP status=%d", rec.Code)
					}
					response = decodeTestJSONObject(t, rec.Body.Bytes())
				}
				encoded, err := json.Marshal(response)
				if err != nil {
					t.Fatal(err)
				}
				var envelope struct {
					ID     json.RawMessage `json:"id"`
					Error  json.RawMessage `json:"error"`
					Result struct {
						IsError bool `json:"isError"`
						Content []struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal(encoded, &envelope); err != nil {
					t.Fatal(err)
				}
				if string(envelope.ID) != requestID {
					t.Fatalf("response ID=%s, want %s", envelope.ID, requestID)
				}
				if test.name == "response_at_limit" && len(encoded) != maxConfiguredHTTPResponseBytes {
					t.Fatalf("boundary response size=%d, want %d", len(encoded), maxConfiguredHTTPResponseBytes)
				}
				if len(envelope.Error) != 0 || envelope.Result.IsError != (test.wantError != "") {
					t.Fatalf("unexpected MCP error: %s", encoded)
				}
				wantText := test.body
				if test.wantError != "" {
					wantText = test.wantError
				}
				content := envelope.Result.Content
				if len(content) != 1 || content[0].Type != "text" || content[0].Text != wantText {
					t.Fatal("MCP result text differs from expected body or error")
				}
				for _, stage := range []string{"body", "out", "push_param", "push_body", "push_out"} {
					_, err := os.Stat(filepath.Join(dir, stage))
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					want := stage == "body" || stage == "out" || test.wantError == ""
					if (err == nil) != want {
						t.Errorf("%s executed=%v, want %v", stage, err == nil, want)
					}
				}
			})
		}
	}
}

func TestMCPStdioContinuesAfterOversizedToolResponse(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })
	marker := filepath.Join(t.TempDir(), "pushed")
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"tool": {
			Script: writeTestScript(t, `JSON.stringify({result:nyanAllParams.large ? '"'.repeat(800000) : "ok"});`),
			Push:   "events",
		},
		"events": {Script: writeTestScript(t, fmt.Sprintf(`
nyanSaveFile(nyanBase64Encode((nyanGetFile(%q)||"") + (nyanAllParams.large ? "large," : "small,")), %q);
({success:true});`, marker, marker))},
	}, "", [sha256.Size]byte{})
	server := APIConfig{Type: apiTypeMCP, Transport: "stdio", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "tool"}}}
	input := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":"large","method":"tools/call","params":{"name":"tool","arguments":{"large":true}}}`,
		`{"jsonrpc":"2.0","id":"small","method":"tools/call","params":{"name":"tool","arguments":{"large":false}}}`,
	}, "\n") + "\n")
	var output bytes.Buffer
	if err := serveMCPStdio(input, &output, snapshot, "test_mcp", server); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("stdio response count=%d, want 3", len(lines))
	}
	large := decodeTestJSONObject(t, []byte(lines[1]))
	if large["id"] != "large" || large["error"] != nil {
		t.Fatalf("oversized result was not a correlated Tool response: %#v", large)
	}
	result := large["result"].(map[string]interface{})
	if result["isError"] != true || result["content"].([]interface{})[0].(map[string]interface{})["text"] != "Tool response is too large" {
		t.Fatalf("wrong oversized Tool error: %#v", result)
	}
	small := decodeTestJSONObject(t, []byte(lines[2]))
	if small["id"] != "small" || small["error"] != nil {
		t.Fatalf("next request was not handled: %#v", small)
	}
	result = small["result"].(map[string]interface{})
	if result["isError"] == true || result["structuredContent"].(map[string]interface{})["result"] != "ok" {
		t.Fatalf("next Tool failed: %#v", result)
	}
	pushed, err := os.ReadFile(marker)
	if err != nil || string(pushed) != "small," {
		t.Fatalf("Push executions=%q, want only small; err=%v", pushed, err)
	}
}

func TestMCPCheckOnlyStillAuthenticates(t *testing.T) {
	for _, test := range []struct {
		name, token string
		status      int
	}{
		{name: "missing_token", status: http.StatusUnauthorized},
		{name: "invalid_token", token: "Bearer invalid", status: http.StatusUnauthorized},
		{name: "insufficient_scope", token: "Bearer forbidden", status: http.StatusForbidden},
		{name: "authenticated", token: "Bearer good", status: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t)
			marker := filepath.Join(t.TempDir(), "checked")
			verify := writeTestScript(t, `
if (nyanAllParams.nyan_mode !== undefined) throw new Error("checkOnly reached authentication");
({authenticated:nyanAllParams.authorization === "Bearer good", forbidden:nyanAllParams.authorization === "Bearer forbidden", principal:{user_id:"verified"}});`)
			input := writeTestScript(t, fmt.Sprintf(`
const nyanInputSchema={type:"object",properties:{id:{type:"integer"}},required:["id"],additionalProperties:false};
if (nyanAllParams.mcp_principal.user_id !== "verified") throw new Error("missing verified principal");
nyanSaveFile(nyanBase64Encode("checked"), %q);
({success:true,status:200,result:{checked:true}});`, marker))
			snapshot := newAPIConfigSnapshot(map[string]APIConfig{
				"verify": {Script: verify, Scopes: []string{"tool:read"}},
				"tool":   {ParamCheck: input, Script: writeTestScript(t, `throw new Error("body must not run");`), Scopes: []string{"tool:read"}},
			}, "", [sha256.Size]byte{})
			server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "tool"}}, OAuth: MCPOAuthConfig{VerifyAccess: "verify"}}
			rec := performTestMCPRequest(t, snapshot, server, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":{"id":1,"nyan_mode":"checkOnly"}}}`, test.token)
			if rec.Code != test.status {
				t.Fatalf("status=%d, want %d: %s", rec.Code, test.status, rec.Body.String())
			}
			result := decodeTestJSONObject(t, rec.Body.Bytes())["result"].(map[string]interface{})
			if (result["isError"] == true) != (test.status != http.StatusOK) {
				t.Fatalf("result=%#v", result)
			}
			_, err := os.Stat(marker)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if (err == nil) != (test.status == http.StatusOK) {
				t.Fatalf("paramCheck execution did not follow authentication: %v", err)
			}
		})
	}
}

func TestMCPOutputValidationUsesOutCheck(t *testing.T) {
	for _, transport := range []string{"streamable_http", "stdio"} {
		for _, test := range []struct {
			name, check string
			wantError   bool
		}{
			{name: "allowed_despite_schema_mismatch", check: `({success:true,status:200});`},
			{name: "rejected_by_javascript", check: `({success:false,status:409,error:"output denied by JavaScript"});`, wantError: true},
			{name: "javascript_exception", check: `throw new Error("output check failed");`, wantError: true},
		} {
			t.Run(transport+"/"+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				marker := filepath.Join(t.TempDir(), "out-checked")
				const originalBody = `{"actual":"kept"}`
				input := writeTestScript(t, `
const nyanInputSchema = {type:"object",properties:{id:{type:"integer"}},required:["id"]};
nyanAllParams.checked = true;
({success:true,status:200});`)
				script := writeTestScript(t, fmt.Sprintf(`
if (!nyanAllParams.checked) throw new Error("paramCheck was skipped");
%q;`, originalBody))
				output := writeTestScript(t, fmt.Sprintf(`
const nyanOutputSchema = {type:"object",properties:{expected:{type:"integer"}},required:["expected"],additionalProperties:false};
if (nyanAllParams.nyan_output.body !== %q) throw new Error("wrong original output");
nyanSaveFile(nyanBase64Encode("checked"), %q);
`, originalBody, marker)+test.check)
				snapshot := newAPIConfigSnapshot(map[string]APIConfig{
					"tool": {Type: apiTypeAPI, Script: script, ParamCheck: input, OutCheck: output},
				}, "", [sha256.Size]byte{})
				server := APIConfig{Type: apiTypeMCP, Transport: transport, ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{Name: "tool", API: "tool"}}}
				call := func(message string) map[string]interface{} {
					t.Helper()
					if transport == "stdio" {
						state := mcpStdioReady
						response, reply := handleMCPStdioMessage(snapshot, "test_mcp", server, &state, []byte(message))
						if !reply {
							t.Fatal("stdio did not reply")
						}
						return response
					}
					rec := performTestMCPRequest(t, snapshot, server, message, "")
					if rec.Code != http.StatusOK {
						t.Fatalf("HTTP status=%d body=%s", rec.Code, rec.Body.String())
					}
					return decodeTestJSONObject(t, rec.Body.Bytes())
				}
				// Publishing the schema must remain available even though the API
				// output is accepted or rejected by JavaScript, not by this schema.
				listed := call(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
				encoded, err := json.Marshal(listed)
				if err != nil || !bytes.Contains(encoded, []byte(`"outputSchema"`)) || !bytes.Contains(encoded, []byte(`"expected"`)) {
					t.Fatalf("output schema was not published: %s err=%v", encoded, err)
				}
				response := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tool","arguments":{"id":1}}}`)
				if response["error"] != nil {
					t.Fatalf("MCP protocol error: %#v", response)
				}
				result := response["result"].(map[string]interface{})
				if (result["isError"] == true) != test.wantError {
					t.Fatalf("MCP result=%#v, want error=%v", result, test.wantError)
				}
				data, err := os.ReadFile(marker)
				if err != nil || string(data) != "checked" {
					t.Fatalf("outCheck did not run: marker=%q err=%v", data, err)
				}
				encoded, err = json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if test.name == "allowed_despite_schema_mismatch" {
					if !reflect.DeepEqual(result["structuredContent"], decodeTestJSONObject(t, []byte(originalBody))) {
						t.Fatalf("original output was replaced: %#v", result)
					}
				} else if test.name == "rejected_by_javascript" {
					if !bytes.Contains(encoded, []byte("output denied by JavaScript")) {
						t.Fatalf("JavaScript rejection was replaced: %s", encoded)
					}
				}
			})
		}
	}
}

func newOAuthChecksFixture(t *testing.T) (map[string]APIConfig, APIConfig, func(string) string, func() string) {
	t.Helper()
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	if _, err := testDB.Exec(`CREATE TABLE oauth_stages (stage TEXT);`); err != nil {
		t.Fatal(err)
	}
	markerSQL := filepath.Join(t.TempDir(), "mark.sql")
	writeTestFile(t, markerSQL, `INSERT INTO oauth_stages (stage) VALUES (/*stage*/'unknown');`)
	mark := func(stage string) string { return fmt.Sprintf(`nyanRunSQL(%q, {stage:%q});`, markerSQL, stage) }
	stages := func() string {
		t.Helper()
		rows, err := testDB.Query(`SELECT stage FROM oauth_stages ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var values []string
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				t.Fatal(err)
			}
			values = append(values, value)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(values, ",")
	}
	const allow = `({success:true,status:200,result:{checked:true}});`
	const restrictions = `
if (typeof nyanHostExec !== "undefined" || typeof nyanCallMe !== "undefined" || typeof nyanGetAPI !== "undefined" || typeof nyanSaveFile !== "undefined" || typeof nyanCrypto !== "undefined") throw new Error("unrestricted OAuth VM");
if (nyanRuntimeSettings.issuer !== "https://service.example") throw new Error("missing runtime settings");
if (Object.prototype.hasOwnProperty.call(nyanAllParams, "admin_user_endpoint")) throw new Error("removed administration endpoint was injected");
`
	definition := APIConfig{
		ParamCheck: writeTestScript(t, restrictions+mark("input")+allow),
		Script:     writeTestScript(t, restrictions+mark("body")+`({status:302,contentType:"text/plain",headers:{Location:"https://client.example/done","Set-Cookie":["one=1; HttpOnly","two=2; HttpOnly"]},body:"original"});`),
		OutCheck:   writeTestScript(t, restrictions+mark("output")+allow),
		Runtime:    APIRuntimeConfig{Capabilities: []string{"sql"}, SQLFiles: []string{markerSQL}},
	}
	definitions := map[string]APIConfig{}
	for _, name := range []string{"authorize", "token", "register", "auth_meta", "resource_meta", "verify"} {
		definitions[name] = definition
	}
	for _, name := range []string{"auth_meta", "resource_meta"} {
		metadata := definition
		metadata.Script = writeTestScript(t, `throw new Error("metadata must be generated by Go");`)
		definitions[name] = metadata
	}
	verify := definition
	verify.Script = writeTestScript(t, restrictions+mark("verify")+`({authenticated:nyanAllParams.authorization === "Bearer good",principal:{user_id:"verified"}});`)
	verify.Scopes = []string{"tool:read"}
	definitions["verify"] = verify
	definitions["tool"] = APIConfig{
		ParamCheck: writeTestScript(t, mark("tool_input")+allow),
		Script:     writeTestScript(t, mark("tool_body")+`({success:true,status:200,result:{executed:true}});`),
		Scopes:     []string{"tool:read"},
	}
	server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "tool"}}, OAuth: MCPOAuthConfig{
		AuthorizationServerMetadata: "auth_meta", ProtectedResourceMetadata: "resource_meta", Authorize: "authorize", Token: "token", Register: "register", VerifyAccess: "verify",
	}}
	return definitions, server, mark, stages
}

func TestMCPOAuthRuntimeConfiguration(t *testing.T) {
	for _, tc := range []struct {
		input, want string
		bad         bool
	}{
		{`{}`, "", false},
		{`{"oauthRuntime":null}`, "legacy", false},
		{`{"oauthRuntime":{}}`, "legacy", false},
		{`{"oauthRuntime":{"busyResponse":null}}`, "legacy", false},
		{`{"oauthRuntime":{"busyResponse":"legacy"}}`, "legacy", false},
		{`{"oauthRuntime":{"busyResponse":"serviceUnavailable"}}`, "serviceUnavailable", false},
		{`{"oauthRuntime":{"busyResponse":""}}`, "", true},
		{`{"oauthRuntime":{"busyResponse":"unknown"}}`, "", true},
		{`{"oauthRuntime":{"busyResponse":"ServiceUnavailable"}}`, "", true},
		{`{"oauthRuntime":{"busyResponse":" legacy "}}`, "", true},
		{`{"oauthRuntime":{"busyResponse":503}}`, "", true},
		{`{"oauthRuntime":{"busyResponse":true}}`, "", true},
		{`{"oauthRuntime":[]}`, "", true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var cfg Config
			err := json.Unmarshal([]byte(tc.input), &cfg)
			if tc.bad {
				if err == nil {
					t.Fatal("invalid OAuth runtime setting accepted")
				}
				return
			}
			if err != nil || cfg.MCPOAuthRuntime.BusyResponse != tc.want {
				t.Fatalf("config=%+v err=%v", cfg.MCPOAuthRuntime, err)
			}
			encoded, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(encoded, &Config{}); err != nil {
				t.Fatalf("serialized config cannot be read: %v", err)
			}
		})
	}
}

func TestScriptRuntimeTimeoutConfiguration(t *testing.T) {
	for _, field := range []string{"oauthRuntime", "scheduleRuntime"} {
		for _, tc := range []struct {
			value string
			want  time.Duration
			bad   bool
		}{
			{`null`, 15 * time.Second, false},
			{`{}`, 15 * time.Second, false},
			{`{"timeout":null}`, 15 * time.Second, false},
			{`{"timeout":"60s"}`, time.Minute, false},
			{`{"timeout":"5m"}`, 5 * time.Minute, false},
			{`{"timeout":" 500ms "}`, 500 * time.Millisecond, false},
			{`{"timeout":"0s"}`, 0, false},
			{`{"timeout":"0"}`, 0, false},
			{`{"timeout":0}`, 0, false},
			{`{"timeout":"1"}`, time.Second, false},
			{`{"timeout":1}`, time.Second, false},
			{`{"timeout":"60"}`, time.Minute, false},
			{`{"timeout":60}`, time.Minute, false},
			{`{"timeout":" 1.5 "}`, 1500 * time.Millisecond, false},
			{`{"timeout":1.5}`, 1500 * time.Millisecond, false},
			{`{"timeout":0.000000001}`, time.Nanosecond, false},
			{`{"timeout":"0.000000001"}`, time.Nanosecond, false},
			{`{"timeout":0.0000000001}`, 0, true},
			{`{"timeout":"0.0000000001"}`, 0, true},
			{`{"timeout":"0.1ns"}`, 0, true},
			{`{"timeout":"-0s"}`, 0, true},
			{`{"timeout":-0}`, 0, true},
			{`{"timeout":"-0"}`, 0, true},
			{`{"timeout":"2562047h47m16.854775807s"}`, time.Duration(1<<63 - 1), false},
			{`{"timeout":"2562047h47m16.854775808s"}`, 0, true},
			{`{"timeout":"9223372036.854775807"}`, time.Duration(1<<63 - 1), false},
			{`{"timeout":9223372036.854775807}`, time.Duration(1<<63 - 1), false},
			{`{"timeout":"9223372036.854775808"}`, 0, true},
			{`{"timeout":9223372036.854775808}`, 0, true},
			{`{"timeout":"-1s"}`, 0, true},
			{`{"timeout":"-1"}`, 0, true},
			{`{"timeout":-1}`, 0, true},
			{`{"timeout":""}`, 0, true},
			{`{"timeout":" "}`, 0, true},
			{`{"timeout":"1m30"}`, 0, true},
			{`{"timeout":"1e3"}`, 0, true},
			{`{"timeout":1e3}`, 0, true},
			{`{"timeout":"NaN"}`, 0, true},
			{`{"timeout":"Inf"}`, 0, true},
			{`{"timeout":false}`, 0, true},
			{`{"timeout":{}}`, 0, true},
			{`{"timeout":[]}`, 0, true},
			{`[]`, 0, true},
		} {
			input := fmt.Sprintf(`{%q:%s}`, field, tc.value)
			t.Run(input, func(t *testing.T) {
				var cfg Config
				err := json.Unmarshal([]byte(input), &cfg)
				if tc.bad {
					if err == nil {
						t.Fatal("invalid script runtime timeout accepted")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				wantOAuth, wantSchedule := 15*time.Second, 15*time.Second
				if field == "oauthRuntime" {
					wantOAuth = tc.want
				} else {
					wantSchedule = tc.want
				}
				for pass := 0; pass < 2; pass++ {
					if cfg.MCPOAuthRuntime.Timeout.value() != wantOAuth || cfg.ScheduleRuntime.Timeout.value() != wantSchedule {
						t.Fatalf("timeouts changed: oauth=%v schedule=%v", cfg.MCPOAuthRuntime.Timeout.value(), cfg.ScheduleRuntime.Timeout.value())
					}
					encoded, err := json.Marshal(cfg)
					if err != nil {
						t.Fatal(err)
					}
					cfg = Config{}
					if err := json.Unmarshal(encoded, &cfg); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
	var omitted Config
	if err := json.Unmarshal([]byte(`{}`), &omitted); err != nil || omitted.MCPOAuthRuntime.Timeout.value() != 15*time.Second || omitted.ScheduleRuntime.Timeout.value() != 15*time.Second {
		t.Fatalf("omitted settings changed the historical deadlines: %+v err=%v", omitted, err)
	}
}

func setTestScriptRuntimeTimeouts(t *testing.T, oauth, schedule string) {
	t.Helper()
	oldOAuth, oldSchedule := config.MCPOAuthRuntime, config.ScheduleRuntime
	t.Cleanup(func() { config.MCPOAuthRuntime, config.ScheduleRuntime = oldOAuth, oldSchedule })
	var cfg Config
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"oauthRuntime":{"timeout":%q},"scheduleRuntime":{"timeout":%q}}`, oauth, schedule)), &cfg); err != nil {
		t.Fatal(err)
	}
	config.MCPOAuthRuntime, config.ScheduleRuntime = cfg.MCPOAuthRuntime, cfg.ScheduleRuntime
}

func TestScriptRuntimeTimeoutScope(t *testing.T) {
	resetJavascriptInclude(t)
	loop := `const until=Date.now()+150; while(Date.now()<until){}; ({ok:true});`
	script := writeTestScript(t, loop)
	short, long, unlimited := scriptTimeoutDuration(20*time.Millisecond), scriptTimeoutDuration(time.Second), scriptTimeoutDuration(0)
	for _, tc := range []struct {
		name, oauth, schedule string
		restricted            bool
		wantError             bool
	}{
		{"oauth_short", "20ms", "1s", true, true},
		{"oauth_long", "1s", "1ns", true, false},
		{"oauth_disabled", "0s", "1ns", true, false},
		{"ordinary_api", "1ns", "1ns", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestScriptRuntimeTimeouts(t, tc.oauth, tc.schedule)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			body, err := runScriptInExecution(ctx, nil, []string{script}, nil, APIRuntimeConfig{}, tc.restricted, nil)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
					t.Fatalf("expected deadline error: %s %v", body, err)
				}
			} else if err != nil || body != `{"ok":true}` {
				t.Fatalf("unexpected result: %s %v", body, err)
			}
		})
	}
	for _, tc := range []struct {
		name, timeout string
		runtime       APIRuntimeConfig
		wantError     bool
	}{
		{"restricted_short", "20ms", APIRuntimeConfig{Settings: map[string]interface{}{"value": 1}}, true},
		{"restricted_long", "1s", APIRuntimeConfig{Capabilities: []string{"crypto"}}, false},
		{"restricted_disabled", "0s", APIRuntimeConfig{Settings: map[string]interface{}{"value": 1}}, false},
		{"ordinary_schedule", "1ns", APIRuntimeConfig{}, false},
		{"explicit_short", "1s", APIRuntimeConfig{Timeout: &short}, true},
		{"explicit_long", "1ns", APIRuntimeConfig{Timeout: &long, Settings: map[string]interface{}{"value": 1}}, false},
		{"explicit_disabled", "1ns", APIRuntimeConfig{Timeout: &unlimited, Settings: map[string]interface{}{"value": 1}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestScriptRuntimeTimeouts(t, "1ns", tc.timeout)
			body, err := runScheduleScriptWithSnapshot(nil, scheduleJobConfig{scriptPath: script, runtime: tc.runtime}, nil)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
					t.Fatalf("expected schedule deadline error: %s %v", body, err)
				}
			} else if err != nil || body != `{"ok":true}` {
				t.Fatalf("unexpected schedule result: %s %v", body, err)
			}
		})
	}
}

func TestScriptRuntimeTimeoutBeyondHistoricalLimit(t *testing.T) {
	resetJavascriptInclude(t)
	setTestScriptRuntimeTimeouts(t, "1ns", "1ns")
	long, unlimited := scriptTimeoutDuration(30*time.Second), scriptTimeoutDuration(0)
	script := writeTestScript(t, `nyanAllParams.wait(); ({ok:true});`)
	// Exercise both settings past the old 15-second deadline without busy-looping.
	// Each VM receives its own callback and parameter map; config stays read-only.
	results := make(chan error, 2)
	for _, scheduled := range []bool{false, true} {
		go func(scheduled bool) {
			params := map[string]interface{}{"wait": func() { time.Sleep(16 * time.Second) }}
			var body string
			var err error
			if scheduled {
				job := scheduleJobConfig{scriptPath: script, runtime: APIRuntimeConfig{Timeout: &unlimited, Settings: map[string]interface{}{"enabled": true}}}
				body, err = runScheduleScriptWithSnapshot(nil, job, params)
			} else {
				execution := &oauthScriptExecution{ctx: context.Background(), runtime: effectiveMCPOAuthRuntime(APIConfig{OAuthRuntime: &MCPOAuthRuntimeOverride{Timeout: &long}})}
				body, err = execution.run(nil, script, params, APIRuntimeConfig{})
			}
			if err != nil || body != `{"ok":true}` {
				results <- fmt.Errorf("schedule=%t: result=%s err=%v", scheduled, body, err)
			} else {
				results <- nil
			}
		}(scheduled)
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func TestScriptRuntimeTimeoutExportAndSQLWait(t *testing.T) {
	for _, scenario := range []string{"getter", "sql_wait", "parent_cancel"} {
		t.Run(scenario, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestScriptRuntimeTimeouts(t, "50ms", "1s")
			code := `({get value(){const until=Date.now()+2000; while(Date.now()<until){}; return 1;}});`
			runtimeConfig := APIRuntimeConfig{}
			if scenario == "sql_wait" {
				database := setTestSQLiteDB(t)
				held, err := database.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer held.Rollback()
				query := filepath.Join(t.TempDir(), "select.sql")
				writeTestFile(t, query, `SELECT 1;`)
				code = fmt.Sprintf(`nyanRunSQL(%q);`, query)
				runtimeConfig = APIRuntimeConfig{Capabilities: []string{"sql"}, SQLFiles: []string{query}}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if scenario == "parent_cancel" {
				setTestScriptRuntimeTimeouts(t, "0s", "0s")
				cancel()
			}
			started := time.Now()
			_, err := runScriptInExecution(ctx, nil, []string{writeTestScript(t, code)}, nil, runtimeConfig, true, nil)
			if err == nil || !strings.Contains(err.Error(), "context") || time.Since(started) > time.Second {
				t.Fatalf("configured deadline/cancellation was ignored: elapsed=%v err=%v", time.Since(started), err)
			}
		})
	}
}

func TestOAuthRuntimeTimeoutStages(t *testing.T) {
	for _, stage := range []string{"paramCheck", "script", "outCheck"} {
		t.Run(stage, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestScriptRuntimeTimeouts(t, "1s", "1s")
			config.MCPOAuthRuntime.BusyResponse = "serviceUnavailable"
			allow := writeTestScript(t, `({success:true,status:200});`)
			definition := APIConfig{ParamCheck: allow, Script: writeTestScript(t, `({ok:true});`), OutCheck: allow}
			slow := writeTestScript(t, `const until=Date.now()+2000; while(Date.now()<until){}; ({success:true,status:200});`)
			switch stage {
			case "paramCheck":
				definition.ParamCheck = slow
			case "script":
				definition.Script = slow
			case "outCheck":
				definition.OutCheck = slow
			}
			server := APIConfig{OAuth: MCPOAuthConfig{Token: "token"}}
			timeout := scriptTimeoutDuration(50 * time.Millisecond)
			server.OAuthRuntime = &MCPOAuthRuntimeOverride{Timeout: &timeout}
			started := time.Now()
			rec := performOAuthRuntimeTestRequest(t, map[string]APIConfig{"token": definition}, server, "oauthToken", "")
			if rec.Code != http.StatusInternalServerError || rec.Header().Get("Retry-After") != "" || time.Since(started) > time.Second {
				t.Fatalf("timeout response changed: status=%d headers=%v body=%s elapsed=%v", rec.Code, rec.Header(), rec.Body.String(), time.Since(started))
			}
		})
	}
}

func TestMCPRuntimeOverrideInheritance(t *testing.T) {
	setTestScriptRuntimeTimeouts(t, "2m", "1s")
	config.MCPOAuthRuntime.BusyResponse = "serviceUnavailable"
	for _, tc := range []struct {
		input, busy string
		timeout     time.Duration
	}{
		{`null`, "serviceUnavailable", 2 * time.Minute},
		{`{}`, "serviceUnavailable", 2 * time.Minute},
		{`{"timeout":null,"busyResponse":null}`, "serviceUnavailable", 2 * time.Minute},
		{`{"timeout":"5s"}`, "serviceUnavailable", 5 * time.Second},
		{`{"timeout":"5"}`, "serviceUnavailable", 5 * time.Second},
		{`{"timeout":5}`, "serviceUnavailable", 5 * time.Second},
		{`{"timeout":"0"}`, "serviceUnavailable", 0},
		{`{"timeout":0}`, "serviceUnavailable", 0},
		{`{"busyResponse":"legacy"}`, "legacy", 2 * time.Minute},
		{`{"timeout":"0s","busyResponse":"legacy"}`, "legacy", 0},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var server APIConfig
			if err := json.Unmarshal([]byte(`{"type":"mcp","oauthRuntime":`+tc.input+`}`), &server); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				got := effectiveMCPOAuthRuntime(server)
				if got.Timeout.value() != tc.timeout || got.BusyResponse != tc.busy {
					t.Fatalf("incorrect inheritance: timeout=%v busy=%s", got.Timeout.value(), got.BusyResponse)
				}
				encoded, err := json.Marshal(server)
				if err != nil {
					t.Fatal(err)
				}
				server = APIConfig{}
				if err := json.Unmarshal(encoded, &server); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestAPIRuntimeTimeoutFieldValidation(t *testing.T) {
	for _, tc := range []struct {
		input string
		bad   bool
	}{
		{`{"type":"schedule","runtime":{"timeout":"5m"}}`, false},
		{`{"type":"schedule","runtime":{"timeout":"0s"}}`, false},
		{`{"type":"schedule","runtime":{"timeout":null}}`, false},
		{`{"type":"schedule","runtime":{"timeout":15}}`, false},
		{`{"type":"schedule","runtime":{"timeout":"15"}}`, false},
		{`{"type":"schedule","runtime":{"timeout":0}}`, false},
		{`{"type":"schedule","runtime":{"timeout":"0"}}`, false},
		{`{"type":"schedule","runtime":{"timeout":"-1s"}}`, true},
		{`{"type":"schedule","runtime":{"timeouts":"15s"}}`, true},
		{`{"type":"api","runtime":{"timeout":"15s"}}`, true},
		{`{"type":"ws_client","runtime":{"timeout":"15s"}}`, true},
		{`{"type":"mcp","runtime":{"timeout":"15s"}}`, true},
		{`{"type":"mcp","oauthRuntime":{"timeout":"1m","busyResponse":"legacy"}}`, false},
		{`{"type":"mcp","oauthRuntime":{"timeout":15}}`, false},
		{`{"type":"mcp","oauthRuntime":{"timeout":"15"}}`, false},
		{`{"type":"mcp","oauthRuntime":{"timeout":0}}`, false},
		{`{"type":"mcp","oauthRuntime":{"timeout":"0"}}`, false},
		{`{"type":"mcp","oauthRuntime":{"busyResponse":"wrong"}}`, true},
		{`{"type":"mcp","oauthRuntime":{"busyResponse":503}}`, true},
		{`{"type":"mcp","oauthRuntime":{"timeout":"-1s"}}`, true},
		{`{"type":"mcp","oauthRuntime":{"timeoutSeconds":15}}`, true},
		{`{"type":"api","oauthRuntime":{"timeout":"15s"}}`, true},
		{`{"type":"schedule","oauthRuntime":{}}`, true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var definition APIConfig
			err := json.Unmarshal([]byte(tc.input), &definition)
			if err == nil {
				err = validateAPIConfigKnownFields("example", json.RawMessage(tc.input))
			}
			if err == nil {
				err = validateAPIConfigFieldPlacement("example", definition)
			}
			if (err != nil) != tc.bad {
				t.Fatalf("invalid placement or value: err=%v wantError=%t", err, tc.bad)
			}
		})
	}
}

func TestMCPRuntimeBusyOverridePerServer(t *testing.T) {
	for _, role := range []string{"oauthToken", "oauthValidateAccessToken"} {
		for _, mode := range []string{"legacy", "serviceUnavailable"} {
			t.Run(role+"/"+mode, func(t *testing.T) {
				globalMode := "legacy"
				if mode == "legacy" {
					globalMode = "serviceUnavailable"
				}
				setTestOAuthBusyResponse(t, globalMode)
				definitions, server, _, _ := newOAuthChecksFixture(t)
				definition := definitions[mcpOAuthAPIForRole(server, role)]
				definition.Runtime.Capabilities = append(definition.Runtime.Capabilities, "password")
				definitions[mcpOAuthAPIForRole(server, role)] = definition
				server.OAuthRuntime = &MCPOAuthRuntimeOverride{BusyResponse: &mode}
				release := holdTestOAuthPasswordSlot(t)
				defer release()
				rec := performOAuthRuntimeTestRequest(t, definitions, server, role, "")
				want := http.StatusServiceUnavailable
				if mode == "legacy" {
					want = http.StatusInternalServerError
					if role == "oauthValidateAccessToken" {
						want = http.StatusUnauthorized
					}
				}
				if rec.Code != want {
					t.Fatalf("per-server response ignored: status=%d body=%s", rec.Code, rec.Body.String())
				}
			})
		}
	}
}

func TestScheduleTimeoutOnlyPreservesFunctions(t *testing.T) {
	resetJavascriptInclude(t)
	setTestScriptRuntimeTimeouts(t, "1ns", "1ns")
	code := `if(typeof nyanCallMe!=="function" || typeof nyanGetAPI!=="function") throw new Error("functions restricted"); ({ok:true});`
	var definition APIConfig
	if err := json.Unmarshal([]byte(`{"type":"schedule","runtime":{"timeout":1}}`), &definition); err != nil {
		t.Fatal(err)
	}
	if definition.Runtime.Timeout.value() != time.Second {
		t.Fatal("unitless schedule timeout was not interpreted as seconds")
	}
	body, err := runScheduleScriptWithSnapshot(nil, scheduleJobConfig{scriptPath: writeTestScript(t, code), runtime: definition.Runtime}, nil)
	if err != nil || body != `{"ok":true}` {
		t.Fatalf("timeout changed available functions: %s %v", body, err)
	}
}

func TestAPIRuntimeTimeoutHotReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.json")
	writeTestFile(t, filepath.Join(dir, "script.js"), `({success:true,status:200,result:{ok:true}});`)
	writeConfig := func(timeout string) {
		writeTestFile(t, path, fmt.Sprintf(`{
			"auth_meta":{"type":"api"},
			"resource_meta":{"type":"api"},
			"authorize":{"script":"script.js"},
			"token":{"script":"script.js"},
			"register":{"script":"script.js"},
			"verify":{"script":"script.js","scopes":["read"]},
			"tool":{"script":"script.js","scopes":["read"]},
			"mcp":{"type":"mcp","transport":"streamable_http","allowedOrigins":["https://example.com"],
				"redirectURIAllowedPrefixes":["https://example.com/"],"tools":["tool"],
				"oauth":{"authorizationServerMetadata":"auth_meta","protectedResourceMetadata":"resource_meta","authorize":"authorize","token":"token","register":"register","verifyAccess":"verify"},
				"oauthRuntime":{"timeout":%s,"busyResponse":"serviceUnavailable"}},
			"job":{"type":"schedule","script":"script.js","trigger":{"type":"cron","value":"0 0 1 1 *"},"runtime":{"timeout":%s}}
		}`, timeout, timeout))
	}
	writeConfig(`"5m"`)
	initial := loadTestAPIConfig(t, path)
	setTestAPISnapshot(t, initial.Snapshot)
	oldManager := backgroundRuntimes
	manager := newBackgroundRuntimeManager()
	backgroundRuntimes = manager
	manager.reconcile(initial.Snapshot.Schedules, nil)
	t.Cleanup(func() { manager.reconcile(nil, nil); backgroundRuntimes = oldManager })
	manager.mu.Lock()
	job := manager.schedules["job"]
	manager.mu.Unlock()
	writeConfig(`0`)
	observed, reloaded, err := reloadAPIConfigGraphIfChanged(path, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("runtime-only change did not reload: reloaded=%t err=%v", reloaded, err)
	}
	current := currentAPISnapshot()
	if effectiveMCPOAuthRuntime(current.Definitions["mcp"]).Timeout.value() != 0 || current.Schedules["job"].runtime.Timeout.value() != 0 {
		t.Fatal("updated runtime values were not published")
	}
	updated, active := job.currentConfig()
	if !active || updated.runtime.Timeout.value() != 0 {
		t.Fatal("schedule runtime did not receive the new timeout")
	}
	if initial.Snapshot.Schedules["job"].runtime.Timeout.value() != 5*time.Minute || effectiveMCPOAuthRuntime(initial.Snapshot.Definitions["mcp"]).Timeout.value() != 5*time.Minute {
		t.Fatal("reload mutated the previous snapshot")
	}
	writeConfig(`"invalid"`)
	_, reloaded, err = reloadAPIConfigGraphIfChanged(path, observed)
	if err == nil || reloaded || currentAPISnapshot() != current {
		t.Fatalf("invalid runtime replaced the active snapshot: reloaded=%t err=%v", reloaded, err)
	}
}

func setTestOAuthBusyResponse(t *testing.T, mode string) {
	t.Helper()
	old := config.MCPOAuthRuntime
	config.MCPOAuthRuntime = MCPOAuthRuntimeConfig{BusyResponse: mode}
	t.Cleanup(func() { config.MCPOAuthRuntime = old })
}

func holdTestOAuthPasswordSlot(t *testing.T) func() {
	t.Helper()
	select {
	case restrictedPasswordExecutions <- struct{}{}:
	default:
		t.Fatal("password VM slot already occupied")
	}
	release := sync.OnceFunc(func() { <-restrictedPasswordExecutions })
	t.Cleanup(release)
	return release
}

func performOAuthRuntimeTestRequest(t *testing.T, definitions map[string]APIConfig, server APIConfig, role, query string) *httptest.ResponseRecorder {
	t.Helper()
	apiName := mcpOAuthAPIForRole(server, role)
	method, contentType, body := http.MethodPost, "application/x-www-form-urlencoded", "value=1"
	if role == "oauthRegister" {
		contentType, body = "application/json", `{"value":1}`
	}
	if role == "oauthAuthorize" || isMCPOAuthMetadataRole(role) {
		method, body = http.MethodGet, ""
	}
	if role == "oauthValidateAccessToken" {
		apiName, contentType = "mcp", "application/json"
		body = `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"tool","arguments":{}}}`
	}
	req := httptest.NewRequest(method, "https://service.example/"+apiName+query, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Origin", "https://client.example")
	req.RemoteAddr = "127.0.0.1:1234"
	server.AllowedOrigins = []string{"https://client.example"}
	rec := httptest.NewRecorder()
	snapshot := newAPIConfigSnapshot(definitions, "", [sha256.Size]byte{})
	if role == "oauthValidateAccessToken" {
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
		req.Header.Set("Authorization", "Bearer good")
		handleMCPRequestWithSnapshot(snapshot, rec, req, t.Name(), server)
	} else {
		handleMCPOAuthHTTPRequest(snapshot, rec, req, t.Name(), server, apiName, role)
	}
	return rec
}

func TestOAuthRuntimeBusyResponses(t *testing.T) {
	for _, mode := range []string{"", "legacy", "serviceUnavailable"} {
		for _, role := range []string{"oauthAuthorize", "oauthToken", "oauthRegister", "authorizationServerMetadata", "protectedResourceMetadata", "oauthValidateAccessToken"} {
			for _, first := range []string{"input", "without_input", "check_only"} {
				t.Run(mode+"/"+role+"/"+first, func(t *testing.T) {
					setTestOAuthBusyResponse(t, mode)
					definitions, server, _, stages := newOAuthChecksFixture(t)
					apiName := mcpOAuthAPIForRole(server, role)
					definition := definitions[apiName]
					definition.Runtime.Capabilities = []string{"sql", "password"}
					query := ""
					if first == "without_input" {
						definition.ParamCheck = ""
					} else if first == "check_only" {
						query = "?nyan_mode=checkOnly"
					}
					definitions[apiName] = definition
					release := holdTestOAuthPasswordSlot(t)
					rec := performOAuthRuntimeTestRequest(t, definitions, server, role, query)
					wantStatus, wantRetry := http.StatusInternalServerError, ""
					if role == "oauthValidateAccessToken" {
						wantStatus = http.StatusUnauthorized
					}
					if mode == "serviceUnavailable" {
						wantStatus, wantRetry = http.StatusServiceUnavailable, "1"
					}
					if rec.Code != wantStatus || rec.Header().Get("Retry-After") != wantRetry || stages() != "" {
						t.Fatalf("status=%d headers=%v stages=%s body=%s", rec.Code, rec.Header(), stages(), rec.Body.String())
					}
					if mode == "serviceUnavailable" {
						if rec.Header().Get("WWW-Authenticate") != "" || strings.Contains(rec.Body.String(), "mcp/www_authenticate") || strings.Contains(rec.Body.String(), "invalid_token") {
							t.Fatalf("busy response challenges authentication: %v %s", rec.Header(), rec.Body.String())
						}
						if !strings.Contains(rec.Header().Get("Access-Control-Expose-Headers"), "Retry-After") {
							t.Fatalf("Retry-After is not exposed to browsers: %v", rec.Header())
						}
						if role == "oauthValidateAccessToken" {
							response := decodeTestJSONObject(t, rec.Body.Bytes())
							if response["id"] != float64(42) || response["result"].(map[string]interface{})["isError"] != true {
								t.Fatalf("invalid MCP busy result: %s", rec.Body.String())
							}
						} else if rec.Body.String() != "OAuth runtime is busy\n" {
							t.Fatalf("unexpected busy body: %s", rec.Body.String())
						}
					} else if role == "oauthValidateAccessToken" {
						if !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") || !strings.Contains(rec.Body.String(), "mcp/www_authenticate") {
							t.Fatal("legacy authentication challenge changed")
						}
					} else if rec.Body.String() != "OAuth hook failed\n" {
						t.Fatalf("legacy body changed: %s", rec.Body.String())
					}
					release()
					recovered := performOAuthRuntimeTestRequest(t, definitions, server, role, query)
					if recovered.Code >= 400 || stages() == "" {
						t.Fatalf("request did not recover: %d %s", recovered.Code, recovered.Body.String())
					}
				})
			}
		}
	}
}

func TestOAuthRuntimeBusyAfterCompletedStage(t *testing.T) {
	for _, previous := range []string{"input", "body"} {
		t.Run(previous, func(t *testing.T) {
			setTestOAuthBusyResponse(t, "serviceUnavailable")
			definitions, _, mark, stages := newOAuthChecksFixture(t)
			runtimeConfig := definitions["token"].Runtime
			runtimeConfig.Capabilities = []string{"sql", "password"}
			execution := &oauthScriptExecution{ctx: context.Background()}
			first := writeTestScript(t, mark(previous)+`({success:true,status:200});`)
			if previous == "input" {
				if allowed, _, err := runMCPOAuthCheck(execution, nil, first, map[string]interface{}{}, runtimeConfig); err != nil || !allowed {
					t.Fatalf("input failed: allowed=%v err=%v", allowed, err)
				}
			} else if _, err := execution.run(nil, first, nil, runtimeConfig); err != nil {
				t.Fatal(err)
			}
			holdTestOAuthPasswordSlot(t)
			next := writeTestScript(t, mark("must_not_run")+`({success:true,status:200});`)
			var err error
			if previous == "input" {
				_, err = execution.run(nil, next, nil, runtimeConfig)
			} else {
				_, _, err = runMCPOAuthCheck(execution, nil, next, map[string]interface{}{}, runtimeConfig)
			}
			if !errors.Is(err, errRestrictedRuntimeBusy) {
				t.Fatalf("busy error lost: %v", err)
			}
			rec := httptest.NewRecorder()
			if !prepareOAuthRuntimeBusyResponse(rec, fmt.Errorf("wrapped: %w", err), APIConfig{}) || rec.Header().Get("Retry-After") != "" {
				t.Fatalf("late busy response suggests retry: %v", rec.Header())
			}
			if got := stages(); got != previous {
				t.Fatalf("completed stage effects lost or next stage executed: %s", got)
			}
		})
	}
}

func TestOAuthRuntimeBusyModePreservesScriptDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, role, result string
		status             int
	}{
		{"invalid_token", "oauthValidateAccessToken", `({authenticated:false});`, 401},
		{"insufficient_scope", "oauthValidateAccessToken", `({authenticated:false,forbidden:true});`, 403},
		{"verification_exception", "oauthValidateAccessToken", `throw new Error("restricted JavaScript runtime is busy");`, 401},
		{"http_exception", "oauthToken", `throw new Error("restricted JavaScript runtime is busy");`, 500},
		{"script_503", "oauthToken", `({status:503,headers:{"Retry-After":"9"},body:"script busy"});`, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestOAuthBusyResponse(t, "serviceUnavailable")
			definitions, server, _, _ := newOAuthChecksFixture(t)
			apiName := mcpOAuthAPIForRole(server, tc.role)
			definition := definitions[apiName]
			definition.Script = writeTestScript(t, tc.result)
			definitions[apiName] = definition
			rec := performOAuthRuntimeTestRequest(t, definitions, server, tc.role, "")
			if rec.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == 401 || tc.status == 403 {
				code := "invalid_token"
				if tc.status == 403 {
					code = "insufficient_scope"
				}
				if !strings.Contains(rec.Header().Get("WWW-Authenticate"), code) {
					t.Fatalf("authentication challenge changed: %v", rec.Header())
				}
			}
			wantRetry := ""
			if tc.name == "script_503" {
				wantRetry = "9"
				if rec.Body.String() != "script busy" {
					t.Fatal("script busy response was replaced")
				}
			}
			if rec.Header().Get("Retry-After") != wantRetry {
				t.Fatalf("unexpected Retry-After: %v", rec.Header())
			}
		})
	}
}

func TestOAuthChecksHTTPRoutes(t *testing.T) {
	for _, role := range []string{"oauthAuthorize", "oauthToken", "oauthRegister", "authorizationServerMetadata", "protectedResourceMetadata"} {
		for _, test := range []string{"allowed", "output_non_200_success", "input_denied", "output_denied", "input_exception", "output_exception", "invalid_input", "invalid_output", "missing_file", "check_only", "check_only_denied", "check_only_missing", "check_alias"} {
			t.Run(role+"/"+test, func(t *testing.T) {
				definitions, server, mark, stages := newOAuthChecksFixture(t)
				apiName := mcpOAuthAPIForRole(server, role)
				definition := definitions[apiName]
				wantStatus, wantStages := http.StatusFound, "input,body,output"
				if isMCPOAuthMetadataRole(role) {
					wantStatus, wantStages = http.StatusOK, "input,output"
				}
				const denied = `({success:false,status:403,result:{reason:"denied"}});`
				switch test {
				case "output_non_200_success":
					definition.OutCheck = writeTestScript(t, mark("output")+`({success:true,status:503,result:{checked:true}});`)
				case "input_denied", "check_only_denied":
					definition.ParamCheck = writeTestScript(t, mark("input")+denied)
					wantStatus, wantStages = http.StatusForbidden, "input"
				case "output_denied":
					definition.OutCheck = writeTestScript(t, mark("output")+denied)
					wantStatus = http.StatusForbidden
				case "input_exception", "invalid_input", "missing_file":
					check := `throw new Error("private-check-detail");`
					if test == "invalid_input" {
						check = `({success:"true",status:200});`
					}
					definition.ParamCheck = writeTestScript(t, check)
					if test == "missing_file" {
						definition.ParamCheck += ".missing"
					}
					wantStatus, wantStages = http.StatusInternalServerError, ""
				case "output_exception", "invalid_output":
					check := `throw new Error("private-check-detail");`
					if test == "invalid_output" {
						check = `({success:true});`
					}
					definition.OutCheck = writeTestScript(t, check)
					wantStatus, wantStages = http.StatusInternalServerError, strings.TrimSuffix(wantStages, ",output")
				case "check_only":
					wantStatus, wantStages = http.StatusOK, "input"
				case "check_only_missing":
					definition.ParamCheck = ""
					wantStatus, wantStages = http.StatusInternalServerError, ""
				case "check_alias":
					definition.Check, definition.ParamCheck = definition.ParamCheck, ""
				}
				definitions[apiName] = definition
				snapshot := newAPIConfigSnapshot(definitions, "", [sha256.Size]byte{})
				method, contentType, body := http.MethodPost, "application/x-www-form-urlencoded", "value=1"
				if role == "oauthRegister" {
					contentType, body = "application/json", `{"value":1}`
				}
				if role == "oauthAuthorize" || isMCPOAuthMetadataRole(role) {
					method, body = http.MethodGet, ""
				}
				target := "https://service.example/" + apiName
				if strings.HasPrefix(test, "check_only") {
					target += "?nyan_mode=checkOnly"
				}
				req := httptest.NewRequest(method, target, strings.NewReader(body))
				req.Header.Set("Content-Type", contentType)
				req.RemoteAddr = "127.0.0.1:1234"
				rec := httptest.NewRecorder()
				handleMCPOAuthHTTPRequest(snapshot, rec, req, t.Name(), server, apiName, role)
				if rec.Code != wantStatus || stages() != wantStages {
					t.Fatalf("status=%d want=%d stages=%q want=%q body=%s", rec.Code, wantStatus, stages(), wantStages, rec.Body.String())
				}
				if test != "allowed" && test != "check_alias" && test != "output_non_200_success" {
					if rec.Header().Get("Location") != "" || len(rec.Header().Values("Set-Cookie")) != 0 {
						t.Fatalf("script headers escaped: %v", rec.Header())
					}
				} else if !isMCPOAuthMetadataRole(role) {
					if rec.Body.String() != "original" || len(rec.Header().Values("Set-Cookie")) != 2 {
						t.Fatalf("original response lost: %s %v", rec.Body.String(), rec.Header())
					}
				} else {
					value := decodeTestJSONObject(t, rec.Body.Bytes())
					if value["issuer"] == nil && value["resource"] == nil {
						t.Fatalf("missing metadata: %v", value)
					}
				}
				if wantStatus == http.StatusForbidden {
					if !reflect.DeepEqual(decodeTestJSONObject(t, rec.Body.Bytes())["result"], map[string]interface{}{"reason": "denied"}) {
						t.Fatalf("check result lost: %s", rec.Body.String())
					}
				}
				if test == "check_only" && !strings.Contains(rec.Body.String(), `"checked":true`) {
					t.Fatalf("check result lost: %s", rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "private-check-detail") {
					t.Fatal("check exception leaked")
				}
			})
		}
	}
}

func TestOAuthVerifyChecksBeforeMCPTool(t *testing.T) {
	for _, mode := range []string{"normal", "checkOnly"} {
		for _, test := range []string{"allowed", "input_denied", "output_denied", "input_exception", "output_exception", "invalid_check", "non_200_output", "invalid_token"} {
			t.Run(mode+"/"+test, func(t *testing.T) {
				definitions, server, mark, stages := newOAuthChecksFixture(t)
				definition := definitions["verify"]
				const noMode = `if (nyanAllParams.nyan_mode !== undefined) throw new Error("authentication was put in checkOnly mode");`
				definition.ParamCheck = writeTestScript(t, noMode+mark("input")+`({success:true,status:200});`)
				definition.OutCheck = writeTestScript(t, noMode+mark("output")+`
const decision=JSON.parse(nyanAllParams.nyan_output.body);
if (decision.principal.user_id !== "verified") throw new Error("whole decision missing");
nyanAllParams.nyan_output.body = '{"authenticated":false}';
({success:true,status:200});`)
				wantStatus, wantStages := http.StatusUnauthorized, ""
				token := "Bearer good"
				switch test {
				case "allowed", "non_200_output":
					if test == "non_200_output" {
						definition.OutCheck = writeTestScript(t, mark("output")+`({success:true,status:201});`)
					}
					wantStatus, wantStages = http.StatusOK, "input,verify,output,tool_input"
					if mode == "normal" {
						wantStages += ",tool_body"
					}
				case "input_denied":
					// Even a rejection containing a forged authentication decision
					// must be treated as a check rejection, not as verified access.
					definition.ParamCheck = writeTestScript(t, mark("input")+`({success:false,status:403,authenticated:true,allow:true,principal:{user_id:"forged"}});`)
					wantStages = "input"
				case "output_denied":
					result := `({success:false,status:403,authenticated:true,principal:{user_id:"forged"}});`
					definition.OutCheck = writeTestScript(t, mark("output")+result)
					wantStages = "input,verify,output"
				case "input_exception":
					definition.ParamCheck = writeTestScript(t, `throw new Error("private-auth-error");`)
				case "output_exception":
					definition.OutCheck = writeTestScript(t, `throw new Error("private-auth-error");`)
					wantStages = "input,verify"
				case "invalid_check":
					definition.ParamCheck = writeTestScript(t, `({authenticated:true,principal:{user_id:"forged"}});`)
				case "invalid_token":
					token, wantStages = "Bearer invalid", "input,verify,output"
				}
				definitions["verify"] = definition
				snapshot := newAPIConfigSnapshot(definitions, "", [sha256.Size]byte{})
				arguments := `{}`
				if mode == "checkOnly" {
					arguments = `{"nyan_mode":"checkOnly"}`
				}
				message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":` + arguments + `}}`
				req := httptest.NewRequest(http.MethodPost, "https://service.example/mcp", nil)
				req.Header.Set("Authorization", token)
				urls, err := deriveMCPRuntimeURLs(req, "mcp", server)
				if err != nil {
					t.Fatal(err)
				}
				var request MCPJSONRPCRequest
				if err := json.Unmarshal([]byte(message), &request); err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				handleMCPToolCall(snapshot, rec, req, request, t.Name(), server, urls)
				if rec.Code != wantStatus || stages() != wantStages {
					t.Fatalf("status=%d want=%d stages=%q want=%q body=%s", rec.Code, wantStatus, stages(), wantStages, rec.Body.String())
				}
				result := decodeTestJSONObject(t, rec.Body.Bytes())["result"].(map[string]interface{})
				if (result["isError"] == true) != (wantStatus != http.StatusOK) {
					t.Fatalf("wrong Tool result: %v", result)
				}
				if wantStatus == http.StatusUnauthorized && !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
					t.Fatalf("missing challenge: %v", rec.Header())
				}
			})
		}
	}
}

func TestOAuthCheckOnlyHTTPValidation(t *testing.T) {
	for _, test := range []struct {
		name, role, method, contentType, query, body string
		status                                       int
		stages                                       string
	}{
		{name: "query", role: "oauthAuthorize", method: "GET", query: "?nyan_mode=checkOnly", status: 200, stages: "input"},
		{name: "form", role: "oauthToken", method: "POST", contentType: "application/x-www-form-urlencoded", body: "nyan_mode=checkOnly", status: 200, stages: "input"},
		{name: "json", role: "oauthRegister", method: "POST", contentType: "application/json", body: `{"nyan_mode":"checkOnly"}`, status: 200, stages: "input"},
		{name: "form_over_query", role: "oauthToken", method: "POST", contentType: "application/x-www-form-urlencoded", query: "?nyan_mode=checkOnly", body: "nyan_mode=", status: 302, stages: "input,body,output"},
		{name: "json_over_query", role: "oauthRegister", method: "POST", contentType: "application/json", query: "?nyan_mode=checkOnly", body: `{"nyan_mode":""}`, status: 302, stages: "input,body,output"},
		{name: "invalid_mode", role: "oauthAuthorize", method: "GET", query: "?nyan_mode=checkOnyl", status: 400},
		{name: "repeated_mode", role: "oauthAuthorize", method: "GET", query: "?nyan_mode=checkOnly&nyan_mode=checkOnly", status: 400},
		{name: "null_mode", role: "oauthRegister", method: "POST", contentType: "application/json", body: `{"nyan_mode":null}`, status: 400},
		{name: "wrong_method", role: "oauthToken", method: "GET", query: "?nyan_mode=checkOnly", status: 405},
		{name: "metadata_wrong_method", role: "authorizationServerMetadata", method: "POST", query: "?nyan_mode=checkOnly", status: 405},
		{name: "wrong_content_type", role: "oauthToken", method: "POST", contentType: "application/json", query: "?nyan_mode=checkOnly", body: `{}`, status: 415},
		{name: "invalid_json", role: "oauthRegister", method: "POST", contentType: "application/json", query: "?nyan_mode=checkOnly", body: `{`, status: 400},
		{name: "duplicate_json_key", role: "oauthRegister", method: "POST", contentType: "application/json", body: `{"nyan_mode":"checkOnly","nyan_mode":""}`, status: 400},
		{name: "invalid_form", role: "oauthToken", method: "POST", contentType: "application/x-www-form-urlencoded", query: "?nyan_mode=checkOnly", body: "value=%", status: 400},
		{name: "oversized_request", role: "oauthRegister", method: "POST", contentType: "application/json", query: "?nyan_mode=checkOnly", body: strings.Repeat("x", int(defaultReceiveBytes)+1), status: 413},
		{name: "options", role: "oauthAuthorize", method: "OPTIONS", query: "?nyan_mode=checkOnly", status: 204},
		{name: "metadata_options", role: "protectedResourceMetadata", method: "OPTIONS", query: "?nyan_mode=checkOnly", status: 204},
	} {
		t.Run(test.name, func(t *testing.T) {
			definitions, server, _, stages := newOAuthChecksFixture(t)
			apiName := mcpOAuthAPIForRole(server, test.role)
			req := httptest.NewRequest(test.method, "https://service.example/"+apiName+test.query, strings.NewReader(test.body))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("Content-Type", test.contentType)
			rec := httptest.NewRecorder()
			handleMCPOAuthHTTPRequest(newAPIConfigSnapshot(definitions, "", [sha256.Size]byte{}), rec, req, t.Name(), server, apiName, test.role)
			if rec.Code != test.status || stages() != test.stages {
				t.Fatalf("status=%d want=%d stages=%q want=%q body=%s", rec.Code, test.status, stages(), test.stages, rec.Body.String())
			}
		})
	}
}

func TestOAuthCheckResponseBoundaries(t *testing.T) {
	for _, test := range []string{"inspection_copy", "invalid_header", "invalid_content_type", "invalid_status", "missing_input_status", "zero_input_status", "informational_input_status", "informational_output_status", "oversized_body", "oversized_input_check", "oversized_output_check", "non_200_output", "forbidden_sql_input", "forbidden_sql_output"} {
		t.Run(test, func(t *testing.T) {
			definitions, server, mark, stages := newOAuthChecksFixture(t)
			definition := definitions["authorize"]
			wantStatus, wantStages := http.StatusInternalServerError, "input,body"
			query := ""
			switch test {
			case "inspection_copy":
				definition.OutCheck = writeTestScript(t, mark("output")+`
const output=nyanAllParams.nyan_output;
if (output.status !== 302 || output.contentType !== "text/plain" || output.body !== "original" || output.bodyBase64 !== "b3JpZ2luYWw=" || output.bodyLengthBytes !== 8) throw new Error("wrong output metadata");
if (output.headers.Location !== "https://client.example/done" || output.headers["Set-Cookie"].length !== 2) throw new Error("missing response headers");
if (nyanAllParams.nyan_output_body !== output.body || nyanAllParams.nyan_output_status !== 302) throw new Error("missing output aliases");
output.headers.Location="https://changed.example/";
output.headers["Set-Cookie"][0]="changed=1";
output.body="changed";
({success:true,status:200});`)
				wantStatus, wantStages = http.StatusFound, "input,body,output"
			case "invalid_header":
				definition.Script = writeTestScript(t, mark("body")+`({status:302,headers:{Location:"https://client.example/","Set-Cookie":"secret=1",Connection:"close"},body:"original"});`)
			case "invalid_content_type":
				definition.Script = writeTestScript(t, mark("body")+`({status:302,headers:{Location:"https://client.example/","Set-Cookie":"secret=1"},contentType:"text/plain;=",body:"original"});`)
			case "invalid_status":
				definition.Script = writeTestScript(t, mark("body")+`({status:302.5,headers:{"Set-Cookie":"secret=1"},body:"original"});`)
			case "missing_input_status", "zero_input_status", "informational_input_status":
				result := `({success:true});`
				if test == "zero_input_status" {
					result = `({success:true,status:0});`
				} else if test == "informational_input_status" {
					result = `({success:true,status:100});`
				}
				definition.ParamCheck, wantStages = writeTestScript(t, result), ""
			case "informational_output_status":
				definition.OutCheck = writeTestScript(t, `({success:true,status:100});`)
			case "oversized_body":
				definition.Script = writeTestScript(t, mark("body")+fmt.Sprintf(`({status:200,headers:{"Set-Cookie":"secret=1"},body:"x".repeat(%d)});`, maxConfiguredHTTPResponseBytes+1))
			case "oversized_input_check", "oversized_output_check":
				path := writeTestScript(t, fmt.Sprintf(`({success:true,status:200,result:"x".repeat(%d)});`, maxConfiguredHTTPResponseBytes))
				if test == "oversized_input_check" {
					definition.ParamCheck, wantStages, query = path, "", "?nyan_mode=checkOnly"
				} else {
					definition.OutCheck = path
				}
			case "non_200_output":
				definition.OutCheck = writeTestScript(t, mark("output")+`({success:true,status:201,result:{checked:true}});`)
				wantStatus, wantStages = http.StatusFound, "input,body,output"
			case "forbidden_sql_input", "forbidden_sql_output":
				forbidden := filepath.Join(t.TempDir(), "forbidden.sql")
				writeTestFile(t, forbidden, `INSERT INTO oauth_stages VALUES ('forbidden');`)
				path := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q, {}); ({success:true,status:200});`, forbidden))
				if test == "forbidden_sql_input" {
					definition.ParamCheck, wantStages = path, ""
				} else {
					definition.OutCheck = path
				}
			}
			definitions["authorize"] = definition
			req := httptest.NewRequest(http.MethodGet, "https://service.example/authorize"+query, nil)
			rec := httptest.NewRecorder()
			handleMCPOAuthHTTPRequest(newAPIConfigSnapshot(definitions, "", [sha256.Size]byte{}), rec, req, t.Name(), server, "authorize", "oauthAuthorize")
			if rec.Code != wantStatus || stages() != wantStages {
				t.Fatalf("status=%d want=%d stages=%q want=%q body=%.200s", rec.Code, wantStatus, stages(), wantStages, rec.Body.String())
			}
			if test == "inspection_copy" || test == "non_200_output" {
				if rec.Body.String() != "original" || rec.Header().Get("Location") != "https://client.example/done" || rec.Header().Values("Set-Cookie")[0] != "one=1; HttpOnly" {
					t.Fatalf("response mutated: %s %v", rec.Body.String(), rec.Header())
				}
			} else if rec.Header().Get("Location") != "" || len(rec.Header().Values("Set-Cookie")) != 0 {
				t.Fatalf("script headers escaped: %v", rec.Header())
			}
		})
	}
}

func TestOAuthMetadataChecksUseExecutionLimits(t *testing.T) {
	for _, role := range []string{"authorizationServerMetadata", "protectedResourceMetadata"} {
		for _, limit := range []string{"rate", "concurrency"} {
			t.Run(role+"/"+limit, func(t *testing.T) {
				definitions, server, _, stages := newOAuthChecksFixture(t)
				apiName := mcpOAuthAPIForRole(server, role)
				server.RateLimit = &HTTPRateLimitConfig{Requests: 1, Window: "1m"}
				wantStatus, wantStages := http.StatusTooManyRequests, "input,output"
				if limit == "concurrency" {
					server.MaxConcurrent = 1
					release, acquired := acquireMCPExecutionSlot(t.Name()+":oauth:"+role, 1)
					if !acquired {
						t.Fatal("failed to acquire test slot")
					}
					defer release()
					wantStatus, wantStages = http.StatusServiceUnavailable, ""
				}
				snapshot := newAPIConfigSnapshot(definitions, "", [sha256.Size]byte{})
				call := func() *httptest.ResponseRecorder {
					rec := httptest.NewRecorder()
					handleMCPOAuthHTTPRequest(snapshot, rec, httptest.NewRequest(http.MethodGet, "https://service.example/"+apiName, nil), t.Name(), server, apiName, role)
					return rec
				}
				if limit == "rate" {
					if rec := call(); rec.Code != http.StatusOK {
						t.Fatalf("first request: %d %s", rec.Code, rec.Body.String())
					}
				}
				rec := call()
				if rec.Code != wantStatus || stages() != wantStages || rec.Header().Get("Retry-After") == "" {
					t.Fatalf("status=%d stages=%q headers=%v", rec.Code, stages(), rec.Header())
				}
			})
		}
	}
}

func TestMCPOAuthResponsesWithoutHTTPMode(t *testing.T) {
	for _, test := range []struct {
		name, result, contentType, body, location string
		status                                    int
	}{
		{name: "json", result: `({status:201,contentType:"application/json",headers:{"X-Script":"ok"},body:{created:true}})`, status: 201, contentType: "application/json", body: `{"created":true}`},
		{name: "html", result: `({status:200,contentType:"text/html; charset=utf-8",body:"<h1>Authorize</h1>"})`, status: 200, contentType: "text/html; charset=utf-8", body: "<h1>Authorize</h1>"},
		{name: "redirect", result: `({status:302,headers:{Location:"https://client.example/complete"},body:""})`, status: 302, location: "https://client.example/complete"},
		{name: "invalid_status", result: `({status:700,body:"must not be sent"})`, status: 500},
		{name: "hop_by_hop_header", result: `({status:200,headers:{Connection:"close"},body:"must not be sent"})`, status: 500},
		{name: "content_length", result: `({status:200,headers:{"Content-Length":"2"},body:"must not be sent"})`, status: 500},
		{name: "header_newline", result: `({status:200,headers:{"X-Test":"ok\r\nInjected: yes"},body:"must not be sent"})`, status: 500},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t)
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "oauth.js"), test.result+";")
			apiPath := filepath.Join(dir, "api.json")
			writeTestFile(t, apiPath, `{
  "auth_meta":{"type":"api"},
  "resource_meta":{"type":"api"},
  "authorize":{"type":"api","script":"oauth.js"},
  "token":{"type":"api","script":"oauth.js"},
  "register":{"type":"api","script":"oauth.js"},
  "verify":{"type":"api","script":"oauth.js","scopes":["example:read"]},
  "tool":{"type":"api","script":"oauth.js","scopes":["example:read"]},
  "mcp":{"type":"mcp","transport":"streamable_http","allowedOrigins":["https://client.example"],"redirectURIAllowedPrefixes":["https://client.example/"],"oauth":{"authorizationServerMetadata":"auth_meta","protectedResourceMetadata":"resource_meta","authorize":"authorize","token":"token","register":"register","verifyAccess":"verify"},"tools":["tool"]}
}`)
			loaded := loadTestAPIConfig(t, apiPath)
			setTestAPISnapshot(t, loaded.Snapshot)
			rec := httptest.NewRecorder()
			unifiedHandler(rec, httptest.NewRequest(http.MethodGet, "https://service.example/authorize", nil))
			if rec.Code != test.status {
				t.Fatalf("OAuth response status=%d, want %d; body=%s", rec.Code, test.status, rec.Body.String())
			}
			if test.status == http.StatusInternalServerError {
				if strings.Contains(rec.Body.String(), "must not be sent") {
					t.Fatal("invalid OAuth response body was sent")
				}
				return
			}
			if rec.Body.String() != test.body || rec.Header().Get("Location") != test.location {
				t.Fatalf("OAuth response body=%q headers=%v", rec.Body.String(), rec.Header())
			}
			if test.contentType != "" && rec.Header().Get("Content-Type") != test.contentType {
				t.Fatalf("OAuth Content-Type=%q", rec.Header().Get("Content-Type"))
			}
			if test.name == "json" && rec.Header().Get("X-Script") != "ok" {
				t.Fatal("JavaScript response header was lost")
			}
		})
	}
}

func TestNyan8CompatibleOAuthAPIRegistersClientInSQLite(t *testing.T) {
	t.Skip("OAuth運用資材をNyanQL本体から分離しているため一時停止")
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	migrateOAuthTestDatabase(t, testDB)

	loaded, err := loadAPIConfigFile(oauthTestAssetPath(t, "api.vps.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := loaded.Snapshot.Definitions["mcp"]
	body := `{"redirect_uris":["https://chatgpt.com/connector/oauth/callback"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"],"scope":"stamps:read offline_access","client_name":"NyanQL test"}`
	req := httptest.NewRequest(http.MethodPost, "https://stamp.necomori.asia/oauth/register", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handleMCPOAuthHTTPRequest(loaded.Snapshot, rec, req, "mcp", server, "oauth/register", "oauthRegister")
	if rec.Code != http.StatusCreated {
		t.Fatalf("registration status=%d body=%s", rec.Code, rec.Body.String())
	}
	response := decodeTestJSONObject(t, rec.Body.Bytes())
	clientID, ok := response["client_id"].(string)
	if !ok || !strings.HasPrefix(clientID, "nyan_client_") {
		t.Fatalf("registration response = %#v", response)
	}
	var storedClientID string
	if err := testDB.QueryRow(`SELECT client_id FROM oauth_clients WHERE client_id = ?`, clientID).Scan(&storedClientID); err != nil {
		t.Fatalf("SQLite OAuth client was not stored: %v", err)
	}
}

func TestMCPToolsListSupportsGeneratedSQLSchemas(t *testing.T) {
	dir := t.TempDir()
	query := filepath.Join(dir, "list.sql")
	writeTestFile(t, query, `SELECT id, stamp_date FROM stamps ORDER BY stamp_date DESC;`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"sql_list": {
			SQL:         []string{query},
			Description: "List stamps from SQL",
		},
	}, "", [sha256.Size]byte{})
	serverConfig := APIConfig{Tools: []MCPToolConfig{{
		Name: "list_stamps",
		API:  "sql_list",
		SecuritySchemes: []MCPSecurityScheme{{
			Type: "noauth",
		}},
	}}}

	rec := performTestMCPRequest(t, snapshot, serverConfig, `{"jsonrpc":"2.0","id":"sql-list","method":"tools/list","params":{}}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	response := decodeTestJSONObject(t, rec.Body.Bytes())
	tools := response["result"].(map[string]interface{})["tools"].([]interface{})
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want one generated SQL tool", tools)
	}
	tool := tools[0].(map[string]interface{})
	outputSchema := tool["outputSchema"].(map[string]interface{})
	required := outputSchema["required"].([]interface{})
	if !reflect.DeepEqual(required, []interface{}{"success", "status", "result"}) {
		t.Fatalf("generated SQL output required = %#v", required)
	}
	items := outputSchema["properties"].(map[string]interface{})["result"].(map[string]interface{})["items"].(map[string]interface{})
	if !reflect.DeepEqual(items["required"], []interface{}{"id", "stamp_date"}) {
		t.Fatalf("generated SQL item required = %#v", items["required"])
	}
}

func TestMCPToolCallValidatesArgumentsAndHonorsGuard(t *testing.T) {
	t.Skip("旧guard方式は独立OAuth API参照方式へ置換済み")
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	guardScript := filepath.Join(dir, "guard.js")
	paramCheck := filepath.Join(dir, "param_check.js")
	targetScript := filepath.Join(dir, "target.js")
	writeTestFile(t, guardScript, `
(function () {
  const challenge = 'Bearer resource_metadata="http://localhost/.well-known/oauth-protected-resource/mcp"';
  if (nyanRequest.headers.authorization !== "Bearer good-token") {
    return JSON.stringify({allow:false,status:401,headers:{"WWW-Authenticate":challenge},mcpMeta:{"mcp/www_authenticate":[challenge]}});
  }
  return JSON.stringify({allow:true,status:200,principal:{subject:"user-1"}});
})()
`)
	writeTestFile(t, paramCheck, `
const nyanInputSchema = {
  type: "object",
  properties: {id: {type: "integer"}},
  required: ["id"],
  additionalProperties: false
};
({success:true,status:200,error:null});
`)
	writeTestFile(t, targetScript, `
JSON.stringify({success:true,status:200,result:{id:nyanAllParams.id,subject:nyanAllParams.nyan_guard.subject}});
`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"guard": {
			Script:  guardScript,
			Runtime: APIRuntimeConfig{},
		},
		"target": {Script: targetScript, ParamCheck: paramCheck, Description: "target"},
	}, "", [sha256.Size]byte{})
	serverConfig := APIConfig{
		Resource: "http://localhost/mcp",
		Guard:    MCPGuardConfig{API: "guard"},
		Tools: []MCPToolConfig{{
			Name: "target",
			API:  "target",
			SecuritySchemes: []MCPSecurityScheme{{
				Type:   "oauth2",
				Scopes: []string{"target:read"},
			}},
		}},
	}

	invalid := performTestMCPRequest(t, snapshot, serverConfig, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"target","arguments":{"id":"not-an-integer"}}}`, "Bearer good-token")
	invalidResponse := decodeTestJSONObject(t, invalid.Body.Bytes())
	invalidResult := invalidResponse["result"].(map[string]interface{})
	if invalidResult["isError"] != true || !strings.Contains(invalidResult["content"].([]interface{})[0].(map[string]interface{})["text"].(string), "arguments") {
		t.Fatalf("invalid argument result = %#v", invalidResult)
	}

	denied := performTestMCPRequest(t, snapshot, serverConfig, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"target","arguments":{"id":7}}}`, "")
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("denied HTTP status = %d; body=%s", denied.Code, denied.Body.String())
	}
	if got := denied.Header().Get("WWW-Authenticate"); !strings.Contains(got, "resource_metadata=") {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	deniedResult := decodeTestJSONObject(t, denied.Body.Bytes())["result"].(map[string]interface{})
	if deniedResult["isError"] != true {
		t.Fatalf("denied result = %#v", deniedResult)
	}
	meta := deniedResult["_meta"].(map[string]interface{})
	if len(meta["mcp/www_authenticate"].([]interface{})) != 1 {
		t.Fatalf("denied MCP metadata = %#v", meta)
	}

	allowed := performTestMCPRequest(t, snapshot, serverConfig, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"target","arguments":{"id":7}}}`, "Bearer good-token")
	if allowed.Code != http.StatusOK {
		t.Fatalf("allowed HTTP status = %d; body=%s", allowed.Code, allowed.Body.String())
	}
	allowedResponse := decodeTestJSONObject(t, allowed.Body.Bytes())
	if _, exists := allowedResponse["error"]; exists {
		t.Fatalf("allowed response = %#v", allowedResponse)
	}
	allowedResult := allowedResponse["result"].(map[string]interface{})
	structured := allowedResult["structuredContent"].(map[string]interface{})
	result := structured["result"].(map[string]interface{})
	if result["id"] != float64(7) || result["subject"] != "user-1" {
		t.Fatalf("structuredContent = %#v", structured)
	}
	if len(allowedResult["content"].([]interface{})) != 1 {
		t.Fatalf("content = %#v", allowedResult["content"])
	}
}

func TestOAuthSQLiteEndToEndWithRealAssets(t *testing.T) {
	t.Skip("旧MCP guard配線の統合テスト。SQLite OAuthは新API参照形式の専用テストで検証する")
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	migrateOAuthTestDatabase(t, testDB)

	targetScript := writeTestScript(t, `
JSON.stringify({
  success: true,
  status: 200,
  result: {
    echo: nyanAllParams.echo,
    api: nyanAllParams.api,
    username: nyanAllParams.nyan_guard.username,
    clientId: nyanAllParams.nyan_guard.clientId,
    hasInjectedMode: Object.prototype.hasOwnProperty.call(nyanAllParams, "nyan_mode"),
    hasInjectedRequest: Object.prototype.hasOwnProperty.call(nyanAllParams, "nyan_request")
  }
});
`)
	snapshot := newOAuthIntegrationTestSnapshot(t, targetScript)
	setTestAPISnapshot(t, snapshot)

	oversized := strings.Repeat("x", int(defaultReceiveBytes)+1)
	tooLargeRegister := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/register", "application/json", oversized, nil)
	if tooLargeRegister.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized registration status = %d, want %d; body=%s", tooLargeRegister.Code, http.StatusRequestEntityTooLarge, tooLargeRegister.Body.String())
	}
	var clientCount int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM oauth_clients`).Scan(&clientCount); err != nil {
		t.Fatal(err)
	}
	if clientCount != 0 {
		t.Fatalf("clients after oversized registration = %d, want 0", clientCount)
	}
	tooLargeMCP := performOAuthTestMCPRequest(t, oversized, "")
	if tooLargeMCP.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized MCP status = %d, want %d; body=%s", tooLargeMCP.Code, http.StatusRequestEntityTooLarge, tooLargeMCP.Body.String())
	}

	protectedMetadata := performOAuthTestHTTPRequest(t, http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "", "", nil)
	if protectedMetadata.Code != http.StatusOK {
		t.Fatalf("protected resource metadata status = %d; body=%s", protectedMetadata.Code, protectedMetadata.Body.String())
	}
	protectedMetadataBody := decodeTestJSONObject(t, protectedMetadata.Body.Bytes())
	if protectedMetadataBody["resource"] != oauthIntegrationTestResource || !reflect.DeepEqual(protectedMetadataBody["authorization_servers"], []interface{}{oauthIntegrationTestIssuer}) || !reflect.DeepEqual(protectedMetadataBody["scopes_supported"], []interface{}{"stamps:read", "offline_access"}) {
		t.Fatalf("protected resource metadata = %#v", protectedMetadataBody)
	}
	authorizationMetadata := performOAuthTestHTTPRequest(t, http.MethodGet, "/.well-known/oauth-authorization-server", "", "", nil)
	if authorizationMetadata.Code != http.StatusOK {
		t.Fatalf("authorization server metadata status = %d; body=%s", authorizationMetadata.Code, authorizationMetadata.Body.String())
	}
	authorizationMetadataBody := decodeTestJSONObject(t, authorizationMetadata.Body.Bytes())
	if authorizationMetadataBody["issuer"] != oauthIntegrationTestIssuer || authorizationMetadataBody["authorization_endpoint"] != oauthIntegrationTestIssuer+"/oauth/authorize" || !reflect.DeepEqual(authorizationMetadataBody["code_challenge_methods_supported"], []interface{}{"S256"}) || !reflect.DeepEqual(authorizationMetadataBody["grant_types_supported"], []interface{}{"authorization_code", "refresh_token"}) {
		t.Fatalf("authorization server metadata = %#v", authorizationMetadataBody)
	}

	// User provisioning belongs to the application; seed the test account directly.
	passwordHash, err := hashPasswordArgon2ID("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`INSERT INTO oauth_users(username, password_hash) VALUES (?, ?)`, "integration-user", passwordHash); err != nil {
		t.Fatal(err)
	}

	const callbackURL = "https://chatgpt.com/connector/oauth/integration-callback"
	badDCR := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/register", "application/json", `{
		"client_name":"Untrusted redirect",
		"redirect_uris":["https://attacker.example/callback"],
		"grant_types":["authorization_code","refresh_token"],
		"response_types":["code"],
		"token_endpoint_auth_method":"none",
		"scope":"stamps:read offline_access"
	}`, nil)
	if badDCR.Code != http.StatusBadRequest {
		t.Fatalf("untrusted DCR status = %d; body=%s", badDCR.Code, badDCR.Body.String())
	}

	const registrationBody = `{
			"client_name":"ChatGPT integration test",
			"redirect_uris":["https://chatgpt.com/connector/oauth/integration-callback"],
			"response_types":["code"],
			"token_endpoint_auth_method":"none"
		}`
	dcr := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/register", "application/json", registrationBody, nil)
	if dcr.Code != http.StatusCreated {
		t.Fatalf("DCR status = %d; body=%s", dcr.Code, dcr.Body.String())
	}
	dcrBody := decodeTestJSONObject(t, dcr.Body.Bytes())
	clientID, _ := dcrBody["client_id"].(string)
	if !strings.HasPrefix(clientID, "nyan_client_") || dcrBody["token_endpoint_auth_method"] != "none" || !reflect.DeepEqual(dcrBody["grant_types"], []interface{}{"authorization_code", "refresh_token"}) || dcrBody["scope"] != "stamps:read offline_access" {
		t.Fatalf("DCR response = %#v", dcrBody)
	}
	capacityDCR := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/register", "application/json", registrationBody, nil)
	if capacityDCR.Code != http.StatusServiceUnavailable {
		t.Fatalf("DCR capacity status = %d; body=%s", capacityDCR.Code, capacityDCR.Body.String())
	}

	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := sha256Base64URL(verifier)
	authorizationTarget := func(redirectURI, resource string) string {
		query := url.Values{
			"response_type":         {"code"},
			"client_id":             {clientID},
			"redirect_uri":          {redirectURI},
			"resource":              {resource},
			"scope":                 {"stamps:read offline_access"},
			"state":                 {"state-integration"},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}
		return "/oauth/authorize?" + query.Encode()
	}

	badRedirect := performOAuthTestHTTPRequest(t, http.MethodGet, authorizationTarget("https://attacker.example/callback", oauthIntegrationTestResource), "", "", nil)
	if badRedirect.Code != http.StatusBadRequest {
		t.Fatalf("unregistered redirect status = %d, want %d; location=%q body=%s", badRedirect.Code, http.StatusBadRequest, badRedirect.Header().Get("Location"), badRedirect.Body.String())
	}
	if badRedirect.Header().Get("Location") != "" {
		t.Fatalf("unregistered redirect was followed: %q", badRedirect.Header().Get("Location"))
	}

	badResource := performOAuthTestHTTPRequest(t, http.MethodGet, authorizationTarget(callbackURL, "https://server.example/wrong-resource"), "", "", nil)
	if badResource.Code != http.StatusFound {
		t.Fatalf("invalid resource authorization status = %d; body=%s", badResource.Code, badResource.Body.String())
	}
	badResourceLocation, err := url.Parse(badResource.Header().Get("Location"))
	if err != nil || badResourceLocation.Query().Get("error") != "invalid_target" || badResourceLocation.Query().Get("state") != "state-integration" {
		t.Fatalf("invalid resource redirect = %q, error=%v", badResource.Header().Get("Location"), err)
	}

	authorizeGET := performOAuthTestHTTPRequest(t, http.MethodGet, authorizationTarget(callbackURL, oauthIntegrationTestResource), "", "", nil)
	if authorizeGET.Code != http.StatusOK || !strings.Contains(authorizeGET.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("authorize GET status = %d headers=%#v body=%s", authorizeGET.Code, authorizeGET.Header(), authorizeGET.Body.String())
	}
	if authorizeGET.Header().Get("Referrer-Policy") != "strict-origin" {
		t.Fatalf("authorize Referrer-Policy = %q, want strict-origin", authorizeGET.Header().Get("Referrer-Policy"))
	}
	wantAuthorizeCSP := "default-src 'none'; form-action 'self' https://chatgpt.com; base-uri 'none'; frame-ancestors 'none'"
	if got := authorizeGET.Header().Get("Content-Security-Policy"); got != wantAuthorizeCSP {
		t.Fatalf("authorize Content-Security-Policy = %q, want %q", got, wantAuthorizeCSP)
	}
	requestID := extractTestHTMLInputValue(t, authorizeGET.Body.String(), "request_id")
	var csrfCookie *http.Cookie
	for _, cookie := range authorizeGET.Result().Cookies() {
		if strings.HasPrefix(cookie.Name, "nyan_oauth_csrf_") {
			csrfCookie = cookie
			break
		}
	}
	expectedCSRFCookieName := "nyan_oauth_csrf_" + sha256Hash(requestID)[:32]
	if csrfCookie == nil || csrfCookie.Name != expectedCSRFCookieName || csrfCookie.Value == "" || !csrfCookie.HttpOnly || !csrfCookie.Secure {
		t.Fatalf("authorization CSRF cookie = %#v", csrfCookie)
	}

	parallelAuthorizeGET := performOAuthTestHTTPRequest(t, http.MethodGet, authorizationTarget(callbackURL, oauthIntegrationTestResource), "", "", nil)
	if parallelAuthorizeGET.Code != http.StatusOK {
		t.Fatalf("parallel authorize GET status = %d; body=%s", parallelAuthorizeGET.Code, parallelAuthorizeGET.Body.String())
	}
	parallelRequestID := extractTestHTMLInputValue(t, parallelAuthorizeGET.Body.String(), "request_id")
	var parallelCSRFCookie *http.Cookie
	for _, cookie := range parallelAuthorizeGET.Result().Cookies() {
		if strings.HasPrefix(cookie.Name, "nyan_oauth_csrf_") {
			parallelCSRFCookie = cookie
			break
		}
	}
	if parallelCSRFCookie == nil || parallelCSRFCookie.Name == csrfCookie.Name || parallelCSRFCookie.Name != "nyan_oauth_csrf_"+sha256Hash(parallelRequestID)[:32] {
		t.Fatalf("parallel authorization CSRF cookies = first:%#v second:%#v", csrfCookie, parallelCSRFCookie)
	}

	authorizeForm := url.Values{
		"request_id": {requestID},
		"decision":   {"allow"},
		"username":   {"integration-user"},
		"password":   {"correct horse battery staple"},
	}
	authorizePOST := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/authorize", "application/x-www-form-urlencoded", authorizeForm.Encode(), func(req *http.Request) {
		req.AddCookie(csrfCookie)
		req.AddCookie(parallelCSRFCookie)
	})
	if authorizePOST.Code != http.StatusSeeOther {
		t.Fatalf("authorize POST status = %d; body=%s", authorizePOST.Code, authorizePOST.Body.String())
	}
	clearedCSRFCookies := authorizePOST.Result().Cookies()
	if len(clearedCSRFCookies) != 1 {
		t.Fatalf("cleared authorization CSRF cookies = %#v", clearedCSRFCookies)
	}
	clearedCSRFCookie := clearedCSRFCookies[0]
	if clearedCSRFCookie.Name != csrfCookie.Name || clearedCSRFCookie.MaxAge >= 0 {
		t.Fatalf("cleared authorization CSRF cookie = %#v", clearedCSRFCookie)
	}
	callback, err := url.Parse(authorizePOST.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse authorize redirect %q: %v", authorizePOST.Header().Get("Location"), err)
	}
	code := callback.Query().Get("code")
	if callback.Scheme+"://"+callback.Host+callback.Path != callbackURL || !strings.HasPrefix(code, "nyan_ac_") || callback.Query().Get("state") != "state-integration" {
		t.Fatalf("authorize redirect = %q", callback.String())
	}

	denyForm := url.Values{
		"request_id": {parallelRequestID},
		"decision":   {"deny"},
	}
	denyPOST := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/authorize", "application/x-www-form-urlencoded", denyForm.Encode(), func(req *http.Request) {
		req.AddCookie(csrfCookie)
		req.AddCookie(parallelCSRFCookie)
	})
	if denyPOST.Code != http.StatusSeeOther {
		t.Fatalf("parallel authorize denial status = %d; body=%s", denyPOST.Code, denyPOST.Body.String())
	}
	denialCallback, err := url.Parse(denyPOST.Header().Get("Location"))
	if err != nil || denialCallback.Query().Get("error") != "access_denied" || denialCallback.Query().Get("state") != "state-integration" {
		t.Fatalf("parallel authorize denial redirect = %q, error=%v", denyPOST.Header().Get("Location"), err)
	}
	clearedParallelCSRFCookies := denyPOST.Result().Cookies()
	if len(clearedParallelCSRFCookies) != 1 {
		t.Fatalf("cleared parallel authorization CSRF cookies = %#v", clearedParallelCSRFCookies)
	}
	clearedParallelCSRFCookie := clearedParallelCSRFCookies[0]
	if clearedParallelCSRFCookie.Name != parallelCSRFCookie.Name || clearedParallelCSRFCookie.MaxAge >= 0 {
		t.Fatalf("cleared parallel authorization CSRF cookie = %#v", clearedParallelCSRFCookie)
	}

	var storedCodeHash string
	var consumedAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT code_hash, consumed_at FROM oauth_authorization_codes WHERE client_id = ?`, clientID).Scan(&storedCodeHash, &consumedAt); err != nil {
		t.Fatal(err)
	}
	if storedCodeHash == code || storedCodeHash != sha256Hash(code) || strings.Contains(storedCodeHash, code) || consumedAt.Valid {
		t.Fatalf("stored authorization code = hash:%q plaintext:%q consumed:%#v", storedCodeHash, code, consumedAt)
	}

	tokenRequest := func(codeValue, verifierValue, redirectURI, resource string) *httptest.ResponseRecorder {
		form := url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {codeValue},
			"client_id":     {clientID},
			"redirect_uri":  {redirectURI},
			"code_verifier": {verifierValue},
			"resource":      {resource},
		}
		return performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form.Encode(), nil)
	}

	wrongResourceToken := tokenRequest(code, verifier, callbackURL, "https://server.example/wrong-resource")
	if wrongResourceToken.Code != http.StatusBadRequest || decodeTestJSONObject(t, wrongResourceToken.Body.Bytes())["error"] != "invalid_target" {
		t.Fatalf("wrong resource token response = status:%d body:%s", wrongResourceToken.Code, wrongResourceToken.Body.String())
	}
	wrongRedirectToken := tokenRequest(code, verifier, "https://chatgpt.com/connector/oauth/another-callback", oauthIntegrationTestResource)
	if wrongRedirectToken.Code != http.StatusBadRequest || decodeTestJSONObject(t, wrongRedirectToken.Body.Bytes())["error"] != "invalid_grant" {
		t.Fatalf("wrong redirect token response = status:%d body:%s", wrongRedirectToken.Code, wrongRedirectToken.Body.String())
	}
	wrongVerifierToken := tokenRequest(code, strings.Repeat("A", 43), callbackURL, oauthIntegrationTestResource)
	if wrongVerifierToken.Code != http.StatusBadRequest || decodeTestJSONObject(t, wrongVerifierToken.Body.Bytes())["error"] != "invalid_grant" {
		t.Fatalf("wrong PKCE token response = status:%d body:%s", wrongVerifierToken.Code, wrongVerifierToken.Body.String())
	}
	if err := testDB.QueryRow(`SELECT consumed_at FROM oauth_authorization_codes WHERE code_hash = ?`, storedCodeHash).Scan(&consumedAt); err != nil {
		t.Fatal(err)
	}
	if consumedAt.Valid {
		t.Fatalf("authorization code consumed by a rejected token request: %#v", consumedAt)
	}

	tokenResponse := tokenRequest(code, verifier, callbackURL, oauthIntegrationTestResource)
	if tokenResponse.Code != http.StatusOK {
		t.Fatalf("token status = %d; body=%s", tokenResponse.Code, tokenResponse.Body.String())
	}
	tokenBody := decodeTestJSONObject(t, tokenResponse.Body.Bytes())
	accessToken, _ := tokenBody["access_token"].(string)
	refreshToken, _ := tokenBody["refresh_token"].(string)
	if !strings.HasPrefix(accessToken, "nyan_at_") || !strings.HasPrefix(refreshToken, "nyan_rt_") || tokenBody["token_type"] != "Bearer" || tokenBody["scope"] != "stamps:read offline_access" {
		t.Fatalf("token response = %#v", tokenBody)
	}

	codeReuse := tokenRequest(code, verifier, callbackURL, oauthIntegrationTestResource)
	if codeReuse.Code != http.StatusBadRequest || decodeTestJSONObject(t, codeReuse.Body.Bytes())["error"] != "invalid_grant" {
		t.Fatalf("authorization code reuse response = status:%d body:%s", codeReuse.Code, codeReuse.Body.String())
	}

	var storedTokenHash string
	var revokedAt sql.NullInt64
	var refreshFamilyID sql.NullInt64
	if err := testDB.QueryRow(`SELECT token_hash, revoked_at, refresh_family_id FROM oauth_access_tokens WHERE client_id = ?`, clientID).Scan(&storedTokenHash, &revokedAt, &refreshFamilyID); err != nil {
		t.Fatal(err)
	}
	if storedTokenHash == accessToken || storedTokenHash != sha256Hash(accessToken) || strings.Contains(storedTokenHash, accessToken) || revokedAt.Valid || !refreshFamilyID.Valid {
		t.Fatalf("stored access token = hash:%q plaintext:%q revoked:%#v family:%#v", storedTokenHash, accessToken, revokedAt, refreshFamilyID)
	}

	var initialRefreshID int64
	var initialRefreshFamilyID int64
	var storedRefreshHash string
	var refreshParentID sql.NullInt64
	var refreshConsumedAt sql.NullInt64
	var refreshRevokedAt sql.NullInt64
	var refreshFamilyRevokedAt sql.NullInt64
	if err := testDB.QueryRow(`
		SELECT rt.id, rt.family_id, rt.token_hash, rt.parent_id, rt.consumed_at, rt.revoked_at, f.revoked_at
		FROM oauth_refresh_tokens AS rt
		JOIN oauth_refresh_token_families AS f ON f.id = rt.family_id
		WHERE rt.token_hash = ?`, sha256Hash(refreshToken)).Scan(
		&initialRefreshID,
		&initialRefreshFamilyID,
		&storedRefreshHash,
		&refreshParentID,
		&refreshConsumedAt,
		&refreshRevokedAt,
		&refreshFamilyRevokedAt,
	); err != nil {
		t.Fatal(err)
	}
	if storedRefreshHash == refreshToken || storedRefreshHash != sha256Hash(refreshToken) || strings.Contains(storedRefreshHash, refreshToken) || refreshParentID.Valid || refreshConsumedAt.Valid || refreshRevokedAt.Valid || refreshFamilyRevokedAt.Valid || refreshFamilyID.Int64 <= 0 || refreshFamilyID.Int64 != initialRefreshFamilyID {
		t.Fatalf("stored refresh token = hash:%q plaintext:%q parent:%#v consumed:%#v revoked:%#v familyRevoked:%#v family:%#v", storedRefreshHash, refreshToken, refreshParentID, refreshConsumedAt, refreshRevokedAt, refreshFamilyRevokedAt, refreshFamilyID)
	}

	mcpCallBody := `{"jsonrpc":"2.0","id":"oauth-e2e","method":"tools/call","params":{"name":"oauth_e2e","arguments":{"echo":"hello","api":"attacker","nyan_mode":"checkOnly","nyan_guard":{"username":"attacker"},"nyan_request":{"headers":{"authorization":"Bearer attacker"}}}}}`
	authorizedMCP := performOAuthTestMCPRequest(t, mcpCallBody, "Bearer "+accessToken)
	if authorizedMCP.Code != http.StatusOK {
		t.Fatalf("authorized MCP status = %d; headers=%#v body=%s", authorizedMCP.Code, authorizedMCP.Header(), authorizedMCP.Body.String())
	}
	authorizedResponse := decodeTestJSONObject(t, authorizedMCP.Body.Bytes())
	if _, exists := authorizedResponse["error"]; exists {
		t.Fatalf("authorized MCP response = %#v", authorizedResponse)
	}
	structured := authorizedResponse["result"].(map[string]interface{})["structuredContent"].(map[string]interface{})
	toolResult := structured["result"].(map[string]interface{})
	if toolResult["echo"] != "hello" || toolResult["api"] != "oauth_e2e_target" || toolResult["username"] != "integration-user" || toolResult["clientId"] != clientID || toolResult["hasInjectedMode"] != false || toolResult["hasInjectedRequest"] != false {
		t.Fatalf("authorized MCP structured result = %#v", toolResult)
	}

	refreshTokenRequest := func(refreshValue, requestClientID, resource, requestedScope string) *httptest.ResponseRecorder {
		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {refreshValue},
			"client_id":     {requestClientID},
			"resource":      {resource},
		}
		if requestedScope != "" {
			form.Set("scope", requestedScope)
		}
		return performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form.Encode(), nil)
	}

	wrongClientRefresh := refreshTokenRequest(refreshToken, clientID+"-other", oauthIntegrationTestResource, "")
	if wrongClientRefresh.Code != http.StatusBadRequest || decodeTestJSONObject(t, wrongClientRefresh.Body.Bytes())["error"] != "invalid_grant" {
		t.Fatalf("wrong client refresh response = status:%d body:%s", wrongClientRefresh.Code, wrongClientRefresh.Body.String())
	}
	wrongResourceRefresh := refreshTokenRequest(refreshToken, clientID, "https://server.example/wrong-resource", "")
	if wrongResourceRefresh.Code != http.StatusBadRequest || decodeTestJSONObject(t, wrongResourceRefresh.Body.Bytes())["error"] != "invalid_target" {
		t.Fatalf("wrong resource refresh response = status:%d body:%s", wrongResourceRefresh.Code, wrongResourceRefresh.Body.String())
	}
	elevatedScopeRefresh := refreshTokenRequest(refreshToken, clientID, oauthIntegrationTestResource, "stamps:read offline_access stamps:write")
	if elevatedScopeRefresh.Code != http.StatusBadRequest || decodeTestJSONObject(t, elevatedScopeRefresh.Body.Bytes())["error"] != "invalid_scope" {
		t.Fatalf("elevated scope refresh response = status:%d body:%s", elevatedScopeRefresh.Code, elevatedScopeRefresh.Body.String())
	}
	if err := testDB.QueryRow(`SELECT consumed_at FROM oauth_refresh_tokens WHERE id = ?`, initialRefreshID).Scan(&refreshConsumedAt); err != nil {
		t.Fatal(err)
	}
	if refreshConsumedAt.Valid {
		t.Fatal("refresh token was consumed by a rejected refresh request")
	}

	rotatedResponse := refreshTokenRequest(refreshToken, clientID, oauthIntegrationTestResource, "stamps:read")
	if rotatedResponse.Code != http.StatusOK {
		t.Fatalf("refresh rotation status = %d; body=%s", rotatedResponse.Code, rotatedResponse.Body.String())
	}
	rotatedBody := decodeTestJSONObject(t, rotatedResponse.Body.Bytes())
	rotatedAccessToken, _ := rotatedBody["access_token"].(string)
	rotatedRefreshToken, _ := rotatedBody["refresh_token"].(string)
	if !strings.HasPrefix(rotatedAccessToken, "nyan_at_") || !strings.HasPrefix(rotatedRefreshToken, "nyan_rt_") || rotatedAccessToken == accessToken || rotatedRefreshToken == refreshToken || rotatedBody["scope"] != "stamps:read" {
		t.Fatalf("refresh rotation response = %#v", rotatedBody)
	}

	if err := testDB.QueryRow(`SELECT consumed_at, revoked_at FROM oauth_refresh_tokens WHERE id = ?`, initialRefreshID).Scan(&refreshConsumedAt, &refreshRevokedAt); err != nil {
		t.Fatal(err)
	}
	if !refreshConsumedAt.Valid || refreshRevokedAt.Valid {
		t.Fatalf("rotated source refresh token = consumed:%#v revoked:%#v", refreshConsumedAt, refreshRevokedAt)
	}
	var rotatedRefreshID int64
	var rotatedRefreshFamilyID int64
	var rotatedRefreshParentID sql.NullInt64
	var rotatedRefreshHash string
	var rotatedRefreshScope string
	var rotatedFamilyScope string
	if err := testDB.QueryRow(`
		SELECT rt.id, rt.family_id, rt.parent_id, rt.token_hash, rt.scope, rf.scope
		FROM oauth_refresh_tokens AS rt
		JOIN oauth_refresh_token_families AS rf ON rf.id = rt.family_id
		WHERE rt.token_hash = ?`, sha256Hash(rotatedRefreshToken)).Scan(
		&rotatedRefreshID,
		&rotatedRefreshFamilyID,
		&rotatedRefreshParentID,
		&rotatedRefreshHash,
		&rotatedRefreshScope,
		&rotatedFamilyScope,
	); err != nil {
		t.Fatal(err)
	}
	if rotatedRefreshFamilyID != initialRefreshFamilyID || !rotatedRefreshParentID.Valid || rotatedRefreshParentID.Int64 != initialRefreshID || rotatedRefreshHash != sha256Hash(rotatedRefreshToken) || rotatedRefreshHash == rotatedRefreshToken || rotatedRefreshScope != "stamps:read offline_access" || rotatedFamilyScope != "stamps:read offline_access" {
		t.Fatalf("rotated refresh token = id:%d family:%d parent:%#v hash:%q scope:%q familyScope:%q", rotatedRefreshID, rotatedRefreshFamilyID, rotatedRefreshParentID, rotatedRefreshHash, rotatedRefreshScope, rotatedFamilyScope)
	}
	var rotatedAccessFamilyID sql.NullInt64
	if err := testDB.QueryRow(`SELECT refresh_family_id FROM oauth_access_tokens WHERE token_hash = ?`, sha256Hash(rotatedAccessToken)).Scan(&rotatedAccessFamilyID); err != nil {
		t.Fatal(err)
	}
	if !rotatedAccessFamilyID.Valid || rotatedAccessFamilyID.Int64 != initialRefreshFamilyID {
		t.Fatalf("rotated access-token family = %#v, want %d", rotatedAccessFamilyID, initialRefreshFamilyID)
	}
	rotatedMCP := performOAuthTestMCPRequest(t, mcpCallBody, "Bearer "+rotatedAccessToken)
	if rotatedMCP.Code != http.StatusOK {
		t.Fatalf("rotated access-token MCP status = %d; body=%s", rotatedMCP.Code, rotatedMCP.Body.String())
	}
	rotatedElevatedScope := refreshTokenRequest(rotatedRefreshToken, clientID, oauthIntegrationTestResource, "stamps:read offline_access stamps:write")
	if rotatedElevatedScope.Code != http.StatusBadRequest || decodeTestJSONObject(t, rotatedElevatedScope.Body.Bytes())["error"] != "invalid_scope" {
		t.Fatalf("rotated token elevated-scope response = status:%d body:%s", rotatedElevatedScope.Code, rotatedElevatedScope.Body.String())
	}
	var rotatedConsumedAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT consumed_at FROM oauth_refresh_tokens WHERE id = ?`, rotatedRefreshID).Scan(&rotatedConsumedAt); err != nil {
		t.Fatal(err)
	}
	if rotatedConsumedAt.Valid {
		t.Fatal("rotated refresh token was consumed by an excessive-scope request")
	}

	replayedRefresh := refreshTokenRequest(refreshToken, clientID, oauthIntegrationTestResource, "")
	if replayedRefresh.Code != http.StatusBadRequest || decodeTestJSONObject(t, replayedRefresh.Body.Bytes())["error"] != "invalid_grant" {
		t.Fatalf("refresh replay response = status:%d body:%s", replayedRefresh.Code, replayedRefresh.Body.String())
	}
	if err := testDB.QueryRow(`SELECT revoked_at FROM oauth_refresh_token_families WHERE id = ?`, initialRefreshFamilyID).Scan(&refreshFamilyRevokedAt); err != nil {
		t.Fatal(err)
	}
	if !refreshFamilyRevokedAt.Valid {
		t.Fatal("refresh-token replay did not revoke its family")
	}
	var activeRefreshTokens int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM oauth_refresh_tokens WHERE family_id = ? AND revoked_at IS NULL`, initialRefreshFamilyID).Scan(&activeRefreshTokens); err != nil {
		t.Fatal(err)
	}
	var activeAccessTokens int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM oauth_access_tokens WHERE refresh_family_id = ? AND revoked_at IS NULL`, initialRefreshFamilyID).Scan(&activeAccessTokens); err != nil {
		t.Fatal(err)
	}
	if activeRefreshTokens != 0 || activeAccessTokens != 0 {
		t.Fatalf("active family credentials after replay = refresh:%d access:%d", activeRefreshTokens, activeAccessTokens)
	}
	rotatedAfterReplay := refreshTokenRequest(rotatedRefreshToken, clientID, oauthIntegrationTestResource, "")
	if rotatedAfterReplay.Code != http.StatusBadRequest || decodeTestJSONObject(t, rotatedAfterReplay.Body.Bytes())["error"] != "invalid_grant" {
		t.Fatalf("rotated token after replay response = status:%d body:%s", rotatedAfterReplay.Code, rotatedAfterReplay.Body.String())
	}

	replayedFamilyMCP := performOAuthTestMCPRequest(t, mcpCallBody, "Bearer "+rotatedAccessToken)
	if replayedFamilyMCP.Code != http.StatusUnauthorized {
		t.Fatalf("replayed-family MCP status = %d, want %d; body=%s", replayedFamilyMCP.Code, http.StatusUnauthorized, replayedFamilyMCP.Body.String())
	}
	if !strings.Contains(replayedFamilyMCP.Header().Get("WWW-Authenticate"), `error="invalid_token"`) ||
		!strings.Contains(replayedFamilyMCP.Header().Get("WWW-Authenticate"), `error_description="`) {
		t.Fatalf("replayed-family MCP challenge = %q", replayedFamilyMCP.Header().Get("WWW-Authenticate"))
	}
	replayedFamilyResult := decodeTestJSONObject(t, replayedFamilyMCP.Body.Bytes())["result"].(map[string]interface{})
	if replayedFamilyResult["isError"] != true || len(replayedFamilyResult["_meta"].(map[string]interface{})["mcp/www_authenticate"].([]interface{})) != 1 {
		t.Fatalf("replayed-family MCP result = %#v", replayedFamilyResult)
	}

	secondAuthorizeGET := performOAuthTestHTTPRequest(t, http.MethodGet, authorizationTarget(callbackURL, oauthIntegrationTestResource), "", "", nil)
	if secondAuthorizeGET.Code != http.StatusOK {
		t.Fatalf("second authorize GET status = %d; body=%s", secondAuthorizeGET.Code, secondAuthorizeGET.Body.String())
	}
	secondRequestID := extractTestHTMLInputValue(t, secondAuthorizeGET.Body.String(), "request_id")
	var secondCSRFCookie *http.Cookie
	for _, cookie := range secondAuthorizeGET.Result().Cookies() {
		if cookie.Name == "nyan_oauth_csrf_"+sha256Hash(secondRequestID)[:32] {
			secondCSRFCookie = cookie
			break
		}
	}
	if secondCSRFCookie == nil {
		t.Fatal("second authorization CSRF cookie is missing")
	}
	secondAuthorizeForm := url.Values{
		"request_id": {secondRequestID},
		"decision":   {"allow"},
		"username":   {"integration-user"},
		"password":   {"correct horse battery staple"},
	}
	secondAuthorizePOST := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/authorize", "application/x-www-form-urlencoded", secondAuthorizeForm.Encode(), func(req *http.Request) {
		req.AddCookie(secondCSRFCookie)
	})
	if secondAuthorizePOST.Code != http.StatusSeeOther {
		t.Fatalf("second authorize POST status = %d; body=%s", secondAuthorizePOST.Code, secondAuthorizePOST.Body.String())
	}
	secondCallback, err := url.Parse(secondAuthorizePOST.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	secondCode := secondCallback.Query().Get("code")
	secondTokenResponse := tokenRequest(secondCode, verifier, callbackURL, oauthIntegrationTestResource)
	if secondTokenResponse.Code != http.StatusOK {
		t.Fatalf("second token status = %d; body=%s", secondTokenResponse.Code, secondTokenResponse.Body.String())
	}
	secondTokenBody := decodeTestJSONObject(t, secondTokenResponse.Body.Bytes())
	secondAccessToken, _ := secondTokenBody["access_token"].(string)
	secondRefreshToken, _ := secondTokenBody["refresh_token"].(string)
	if secondAccessToken == "" || secondRefreshToken == "" {
		t.Fatalf("second token response = %#v", secondTokenBody)
	}
	var secondRefreshFamilyID int64
	if err := testDB.QueryRow(`SELECT family_id FROM oauth_refresh_tokens WHERE token_hash = ?`, sha256Hash(secondRefreshToken)).Scan(&secondRefreshFamilyID); err != nil {
		t.Fatal(err)
	}
	revokeForm := url.Values{
		"token":           {secondRefreshToken},
		"client_id":       {clientID},
		"token_type_hint": {"refresh_token"},
	}
	revoke := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", revokeForm.Encode(), nil)
	if revoke.Code != http.StatusOK || revoke.Body.Len() != 0 {
		t.Fatalf("refresh revoke response = status:%d body:%q", revoke.Code, revoke.Body.String())
	}
	var explicitlyRevokedFamilyAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT revoked_at FROM oauth_refresh_token_families WHERE id = ?`, secondRefreshFamilyID).Scan(&explicitlyRevokedFamilyAt); err != nil {
		t.Fatal(err)
	}
	var explicitlyRevokedRefreshAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT revoked_at FROM oauth_refresh_tokens WHERE token_hash = ?`, sha256Hash(secondRefreshToken)).Scan(&explicitlyRevokedRefreshAt); err != nil {
		t.Fatal(err)
	}
	var explicitlyRevokedAccessAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT revoked_at FROM oauth_access_tokens WHERE token_hash = ?`, sha256Hash(secondAccessToken)).Scan(&explicitlyRevokedAccessAt); err != nil {
		t.Fatal(err)
	}
	if !explicitlyRevokedFamilyAt.Valid || !explicitlyRevokedRefreshAt.Valid || !explicitlyRevokedAccessAt.Valid {
		t.Fatalf("explicit refresh revocation = family:%#v refresh:%#v access:%#v", explicitlyRevokedFamilyAt, explicitlyRevokedRefreshAt, explicitlyRevokedAccessAt)
	}
	revokedMCP := performOAuthTestMCPRequest(t, mcpCallBody, "Bearer "+secondAccessToken)
	if revokedMCP.Code != http.StatusUnauthorized {
		t.Fatalf("explicitly revoked-family MCP status = %d, want %d; body=%s", revokedMCP.Code, http.StatusUnauthorized, revokedMCP.Body.String())
	}
}

func TestOAuthRefreshTokenRejectsExpiredAndDisabledPrincipals(t *testing.T) {
	t.Skip("OAuth運用資材をNyanQL本体から分離しているため一時停止")
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	migrateOAuthTestDatabase(t, testDB)

	const clientID = "refresh-validation-client"
	if _, err := testDB.Exec(`INSERT INTO oauth_users(id, username, password_hash) VALUES (1, 'refresh-validation-user', 'unused')`); err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`INSERT INTO oauth_clients(client_id, client_name, token_endpoint_auth_method, grant_types, response_types, scope) VALUES (?, 'Refresh validation', 'none', '["authorization_code","refresh_token"]', '["code"]', 'stamps:read offline_access')`, clientID); err != nil {
		t.Fatal(err)
	}
	targetScript := writeTestScript(t, `JSON.stringify({success:true,status:200,result:{}});`)
	setTestAPISnapshot(t, newOAuthIntegrationTestSnapshot(t, targetScript))

	refreshRequest := func(token string) *httptest.ResponseRecorder {
		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {token},
			"client_id":     {clientID},
			"resource":      {oauthIntegrationTestResource},
		}
		return performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", form.Encode(), nil)
	}
	assertRejectedWithoutConsumption := func(label, token string, tokenID int64) {
		t.Helper()
		response := refreshRequest(token)
		if response.Code != http.StatusBadRequest || decodeTestJSONObject(t, response.Body.Bytes())["error"] != "invalid_grant" {
			t.Fatalf("%s response = status:%d body:%s", label, response.Code, response.Body.String())
		}
		var consumedAt sql.NullInt64
		if err := testDB.QueryRow(`SELECT consumed_at FROM oauth_refresh_tokens WHERE id = ?`, tokenID).Scan(&consumedAt); err != nil {
			t.Fatal(err)
		}
		if consumedAt.Valid {
			t.Fatalf("%s token was consumed: %#v", label, consumedAt)
		}
	}

	logWriter := log.Writer()
	var capturedLogs strings.Builder
	log.SetOutput(&capturedLogs)
	t.Cleanup(func() { log.SetOutput(logWriter) })

	expiredToken, _, expiredTokenID := seedOAuthRefreshTokenTestRecord(t, testDB, clientID, "expired", time.Now().Add(-time.Minute).Unix())
	assertRejectedWithoutConsumption("expired refresh token", expiredToken, expiredTokenID)

	disabledUserToken, _, disabledUserTokenID := seedOAuthRefreshTokenTestRecord(t, testDB, clientID, "disabled-user", time.Now().Add(time.Hour).Unix())
	if _, err := testDB.Exec(`UPDATE oauth_users SET enabled = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	assertRejectedWithoutConsumption("disabled user", disabledUserToken, disabledUserTokenID)
	if _, err := testDB.Exec(`UPDATE oauth_users SET enabled = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	disabledClientToken, _, disabledClientTokenID := seedOAuthRefreshTokenTestRecord(t, testDB, clientID, "disabled-client", time.Now().Add(time.Hour).Unix())
	if _, err := testDB.Exec(`UPDATE oauth_clients SET enabled = 0 WHERE client_id = ?`, clientID); err != nil {
		t.Fatal(err)
	}
	assertRejectedWithoutConsumption("disabled client", disabledClientToken, disabledClientTokenID)
	if _, err := testDB.Exec(`UPDATE oauth_clients SET enabled = 1 WHERE client_id = ?`, clientID); err != nil {
		t.Fatal(err)
	}

	nearExpiry := time.Now().Add(120 * time.Second).Unix()
	nearExpiryToken, nearExpiryFamilyID, _ := seedOAuthRefreshTokenTestRecord(t, testDB, clientID, "near-expiry", nearExpiry)
	nearExpiryResponse := refreshRequest(nearExpiryToken)
	if nearExpiryResponse.Code != http.StatusOK {
		t.Fatalf("near-expiry refresh response = status:%d body:%s", nearExpiryResponse.Code, nearExpiryResponse.Body.String())
	}
	nearExpiryBody := decodeTestJSONObject(t, nearExpiryResponse.Body.Bytes())
	nearExpiryAccessToken, _ := nearExpiryBody["access_token"].(string)
	expiresIn, _ := nearExpiryBody["expires_in"].(float64)
	if nearExpiryAccessToken == "" || expiresIn <= 0 || expiresIn > 120 {
		t.Fatalf("near-expiry token response = %#v", nearExpiryBody)
	}
	var accessExpiresAt int64
	if err := testDB.QueryRow(`SELECT expires_at FROM oauth_access_tokens WHERE token_hash = ? AND refresh_family_id = ?`, sha256Hash(nearExpiryAccessToken), nearExpiryFamilyID).Scan(&accessExpiresAt); err != nil {
		t.Fatal(err)
	}
	if accessExpiresAt > nearExpiry {
		t.Fatalf("near-expiry access expiration = %d, family expiration = %d", accessExpiresAt, nearExpiry)
	}
	revokeAccessForm := url.Values{
		"token":           {nearExpiryAccessToken},
		"client_id":       {clientID},
		"token_type_hint": {"access_token"},
	}
	revokeAccessResponse := performOAuthTestHTTPRequest(t, http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", revokeAccessForm.Encode(), nil)
	if revokeAccessResponse.Code != http.StatusOK || revokeAccessResponse.Body.Len() != 0 {
		t.Fatalf("family-bound access-token revoke response = status:%d body:%q", revokeAccessResponse.Code, revokeAccessResponse.Body.String())
	}
	var nearExpiryFamilyRevokedAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT revoked_at FROM oauth_refresh_token_families WHERE id = ?`, nearExpiryFamilyID).Scan(&nearExpiryFamilyRevokedAt); err != nil {
		t.Fatal(err)
	}
	var activeNearExpiryRefreshTokens int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM oauth_refresh_tokens WHERE family_id = ? AND revoked_at IS NULL`, nearExpiryFamilyID).Scan(&activeNearExpiryRefreshTokens); err != nil {
		t.Fatal(err)
	}
	var activeNearExpiryAccessTokens int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM oauth_access_tokens WHERE refresh_family_id = ? AND revoked_at IS NULL`, nearExpiryFamilyID).Scan(&activeNearExpiryAccessTokens); err != nil {
		t.Fatal(err)
	}
	if !nearExpiryFamilyRevokedAt.Valid || activeNearExpiryRefreshTokens != 0 || activeNearExpiryAccessTokens != 0 {
		t.Fatalf("family-bound access-token revocation = family:%#v activeRefresh:%d activeAccess:%d", nearExpiryFamilyRevokedAt, activeNearExpiryRefreshTokens, activeNearExpiryAccessTokens)
	}

	for _, credential := range []string{expiredToken, disabledUserToken, disabledClientToken, nearExpiryToken} {
		if strings.Contains(capturedLogs.String(), credential) {
			t.Fatalf("refresh token plaintext was written to logs: %q", credential)
		}
	}
}

func TestOAuthConcurrentRefreshAllowsOneRotationThenRevokesFamily(t *testing.T) {
	t.Skip("OAuth運用資材をNyanQL本体から分離しているため一時停止")
	resetJavascriptInclude(t)
	oldDB := db
	oldDBType := dbType
	databasePath := filepath.Join(t.TempDir(), "oauth-refresh-concurrency.db")
	testDB, err := sql.Open("sqlite3", databasePath+"?_foreign_keys=on&_busy_timeout=5000&_journal_mode=WAL")
	if err != nil {
		t.Fatal(err)
	}
	testDB.SetMaxOpenConns(4)
	testDB.SetMaxIdleConns(4)
	if err := testDB.Ping(); err != nil {
		_ = testDB.Close()
		t.Fatal(err)
	}
	db = testDB
	dbType = "sqlite3"
	t.Cleanup(func() {
		_ = testDB.Close()
		db = oldDB
		dbType = oldDBType
	})
	migrateOAuthTestDatabase(t, testDB)

	firstConnection, err := testDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondConnection, err := testDB.Conn(context.Background())
	if err != nil {
		_ = firstConnection.Close()
		t.Fatal(err)
	}
	if stats := testDB.Stats(); stats.MaxOpenConnections < 2 || stats.OpenConnections < 2 {
		_ = secondConnection.Close()
		_ = firstConnection.Close()
		t.Fatalf("SQLite pool does not permit concurrent refresh transactions: %#v", stats)
	}
	if err := secondConnection.Close(); err != nil {
		_ = firstConnection.Close()
		t.Fatal(err)
	}
	if err := firstConnection.Close(); err != nil {
		t.Fatal(err)
	}

	const clientID = "refresh-concurrency-client"
	if _, err := testDB.Exec(`INSERT INTO oauth_users(id, username, password_hash) VALUES (1, 'refresh-concurrency-user', 'unused')`); err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`INSERT INTO oauth_clients(client_id, client_name, token_endpoint_auth_method, grant_types, response_types, scope) VALUES (?, 'Refresh concurrency', 'none', '["authorization_code","refresh_token"]', '["code"]', 'stamps:read offline_access')`, clientID); err != nil {
		t.Fatal(err)
	}
	targetScript := writeTestScript(t, `JSON.stringify({success:true,status:200,result:{}});`)
	setTestAPISnapshot(t, newOAuthIntegrationTestSnapshot(t, targetScript))

	refreshToken, familyID, _ := seedOAuthRefreshTokenTestRecord(t, testDB, clientID, "concurrent", time.Now().Add(time.Hour).Unix())
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
		"resource":      {oauthIntegrationTestResource},
	}
	type refreshResult struct {
		status int
		body   []byte
	}
	results := make(chan refreshResult, 2)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for index := 0; index < 2; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			request := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			recorder := httptest.NewRecorder()
			unifiedHandler(recorder, request)
			results <- refreshResult{status: recorder.Code, body: append([]byte(nil), recorder.Body.Bytes()...)}
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	successes := 0
	rejections := 0
	var successfulAccessToken string
	for result := range results {
		body := decodeTestJSONObject(t, result.body)
		switch {
		case result.status == http.StatusOK:
			successes++
			successfulAccessToken, _ = body["access_token"].(string)
		case result.status == http.StatusBadRequest && body["error"] == "invalid_grant":
			rejections++
		default:
			t.Fatalf("concurrent refresh response = status:%d body:%s", result.status, result.body)
		}
	}
	if successes != 1 || rejections != 1 || successfulAccessToken == "" {
		t.Fatalf("concurrent refresh outcomes = successes:%d rejections:%d accessToken:%q", successes, rejections, successfulAccessToken)
	}

	var familyRevokedAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT revoked_at FROM oauth_refresh_token_families WHERE id = ?`, familyID).Scan(&familyRevokedAt); err != nil {
		t.Fatal(err)
	}
	var activeRefreshTokens int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM oauth_refresh_tokens WHERE family_id = ? AND revoked_at IS NULL`, familyID).Scan(&activeRefreshTokens); err != nil {
		t.Fatal(err)
	}
	var activeAccessTokens int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM oauth_access_tokens WHERE refresh_family_id = ? AND revoked_at IS NULL`, familyID).Scan(&activeAccessTokens); err != nil {
		t.Fatal(err)
	}
	if !familyRevokedAt.Valid || activeRefreshTokens != 0 || activeAccessTokens != 0 {
		t.Fatalf("concurrent replay family state = revoked:%#v activeRefresh:%d activeAccess:%d", familyRevokedAt, activeRefreshTokens, activeAccessTokens)
	}
	var successfulAccessRevokedAt sql.NullInt64
	if err := testDB.QueryRow(`SELECT revoked_at FROM oauth_access_tokens WHERE token_hash = ?`, sha256Hash(successfulAccessToken)).Scan(&successfulAccessRevokedAt); err != nil {
		t.Fatal(err)
	}
	if !successfulAccessRevokedAt.Valid {
		t.Fatal("access token returned by concurrent rotation survived replay detection")
	}
}

func TestMCPRateLimit(t *testing.T) {
	mcpRateBuckets.Lock()
	oldBuckets := mcpRateBuckets.Buckets
	oldCleanup := mcpRateBuckets.LastCleanup
	mcpRateBuckets.Buckets = make(map[string]mcpRateBucket)
	mcpRateBuckets.LastCleanup = time.Time{}
	mcpRateBuckets.Unlock()
	t.Cleanup(func() {
		mcpRateBuckets.Lock()
		mcpRateBuckets.Buckets = oldBuckets
		mcpRateBuckets.LastCleanup = oldCleanup
		mcpRateBuckets.Unlock()
	})

	rateLimited := &HTTPRateLimitConfig{Requests: 2, Window: "1m"}
	now := time.Date(2026, time.August, 8, 0, 0, 0, 0, time.UTC)
	if allowed, _ := configuredRateLimitAllows("oauth_register", rateLimited, "192.0.2.1:1000", now); !allowed {
		t.Fatal("first rate-limited request was rejected")
	}
	if allowed, _ := configuredRateLimitAllows("oauth_register", rateLimited, "192.0.2.1:2000", now.Add(time.Second)); !allowed {
		t.Fatal("second request from same IP was rejected")
	}
	if allowed, retryAfter := configuredRateLimitAllows("oauth_register", rateLimited, "192.0.2.1:3000", now.Add(2*time.Second)); allowed || retryAfter <= 0 {
		t.Fatalf("third request allowed=%t retryAfter=%s", allowed, retryAfter)
	}
	if allowed, _ := configuredRateLimitAllows("oauth_register", rateLimited, "192.0.2.2:1000", now.Add(2*time.Second)); !allowed {
		t.Fatal("different IP incorrectly shared a rate-limit bucket")
	}
	if allowed, _ := configuredRateLimitAllows("oauth_register", rateLimited, "192.0.2.1:4000", now.Add(time.Minute)); !allowed {
		t.Fatal("request after rate-limit window was rejected")
	}

}

func TestMCPOAuthRateLimitBudgets(t *testing.T) {
	mcpRateBuckets.Lock()
	oldBuckets, oldCleanup := mcpRateBuckets.Buckets, mcpRateBuckets.LastCleanup
	mcpRateBuckets.Buckets = make(map[string]mcpRateBucket)
	mcpRateBuckets.LastCleanup = time.Time{}
	mcpRateBuckets.Unlock()
	t.Cleanup(func() {
		mcpRateBuckets.Lock()
		mcpRateBuckets.Buckets, mcpRateBuckets.LastCleanup = oldBuckets, oldCleanup
		mcpRateBuckets.Unlock()
	})
	now := time.Date(2026, time.November, 5, 0, 0, 0, 0, time.UTC)
	remote := "192.0.2.239:1234"

	t.Run("daily_configured_budget", func(t *testing.T) {
		server := APIConfig{RateLimit: &HTTPRateLimitConfig{Requests: 60, Window: "24h"}}
		for i := 0; i < 60; i++ {
			if allowed, _ := mcpOAuthRateLimitAllows(t.Name(), server, "oauthToken", remote, now); !allowed {
				t.Fatalf("request %d was rejected", i+1)
			}
		}
		for _, elapsed := range []time.Duration{250 * time.Millisecond, time.Minute} {
			allowed, retryAfter := mcpOAuthRateLimitAllows(t.Name(), server, "oauthToken", remote, now.Add(elapsed))
			if allowed || retryAfter != 24*time.Hour-elapsed {
				t.Fatalf("after %s: allowed=%t retryAfter=%s", elapsed, allowed, retryAfter)
			}
		}
		if allowed, _ := mcpOAuthRateLimitAllows(t.Name(), server, "oauthToken", remote, now.Add(24*time.Hour)); !allowed {
			t.Fatal("request after daily reset was rejected")
		}
	})

	t.Run("short_window_preserves_role_budget", func(t *testing.T) {
		server := APIConfig{RateLimit: &HTTPRateLimitConfig{Requests: 5, Window: "1s"}}
		for second := 0; second < 2; second++ {
			for i := 0; i < 5; i++ {
				if allowed, _ := mcpOAuthRateLimitAllows(t.Name(), server, "oauthRegister", remote, now.Add(time.Duration(second)*time.Second)); !allowed {
					t.Fatalf("second=%d request=%d was rejected", second, i+1)
				}
			}
		}
		allowed, retryAfter := mcpOAuthRateLimitAllows(t.Name(), server, "oauthRegister", remote, now.Add(2*time.Second))
		if allowed || retryAfter != 58*time.Second {
			t.Fatalf("role budget relaxed: allowed=%t retryAfter=%s", allowed, retryAfter)
		}
		if allowed, _ := mcpOAuthRateLimitAllows(t.Name(), server, "oauthRegister", remote, now.Add(time.Minute)); !allowed {
			t.Fatal("request after role budget reset was rejected")
		}
	})

	t.Run("rejected_attempts_do_not_consume_daily_budget", func(t *testing.T) {
		server := APIConfig{RateLimit: &HTTPRateLimitConfig{Requests: 120, Window: "24h"}}
		for minute := 0; minute < 2; minute++ {
			for i := 0; i < 60; i++ {
				if allowed, _ := mcpOAuthRateLimitAllows(t.Name(), server, "oauthToken", remote, now.Add(time.Duration(minute)*time.Minute)); !allowed {
					t.Fatalf("minute=%d request=%d was rejected", minute, i+1)
				}
			}
			if minute == 0 {
				for i := 0; i < 60; i++ {
					allowed, retryAfter := mcpOAuthRateLimitAllows(t.Name(), server, "oauthToken", remote, now.Add(time.Second))
					if allowed || retryAfter != 59*time.Second {
						t.Fatalf("rejection %d: allowed=%t retryAfter=%s", i+1, allowed, retryAfter)
					}
				}
			}
		}
		allowed, retryAfter := mcpOAuthRateLimitAllows(t.Name(), server, "oauthToken", remote, now.Add(2*time.Minute))
		if allowed || retryAfter != 24*time.Hour-2*time.Minute {
			t.Fatalf("daily budget not enforced: allowed=%t retryAfter=%s", allowed, retryAfter)
		}
	})

	t.Run("identical_budgets_are_not_double_charged", func(t *testing.T) {
		server := APIConfig{RateLimit: &HTTPRateLimitConfig{Requests: 10, Window: "60s"}}
		for i := 0; i < 10; i++ {
			if allowed, _ := mcpOAuthRateLimitAllows(t.Name(), server, "oauthRegister", remote, now); !allowed {
				t.Fatalf("request %d was double charged", i+1)
			}
		}
		if allowed, retryAfter := mcpOAuthRateLimitAllows(t.Name(), server, "oauthRegister", remote, now); allowed || retryAfter != time.Minute {
			t.Fatalf("exhausted budget: allowed=%t retryAfter=%s", allowed, retryAfter)
		}
	})

	t.Run("http_retry_after_uses_longest_wait", func(t *testing.T) {
		server := APIConfig{RateLimit: &HTTPRateLimitConfig{Requests: 60, Window: "24h"}}
		started := time.Now()
		for i := 0; i < 60; i++ {
			if allowed, _ := mcpOAuthRateLimitAllows(t.Name(), server, "oauthToken", remote, started); !allowed {
				t.Fatalf("request %d was rejected", i+1)
			}
		}
		request := httptest.NewRequest(http.MethodPost, "https://service.example/token", strings.NewReader("grant_type=authorization_code"))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.RemoteAddr = remote
		recorder := httptest.NewRecorder()
		handleMCPOAuthHTTPRequest(nil, recorder, request, t.Name(), server, "token", "oauthToken")
		retryAfter, err := strconv.Atoi(recorder.Header().Get("Retry-After"))
		if recorder.Code != http.StatusTooManyRequests || err != nil || retryAfter < 86300 || retryAfter > 86400 {
			t.Fatalf("status=%d Retry-After=%q err=%v", recorder.Code, recorder.Header().Get("Retry-After"), err)
		}
	})
}

func TestMCPOriginPolicies(t *testing.T) {
	mcpRequest := httptest.NewRequest(http.MethodPost, "https://server.example/mcp", nil)
	for _, testCase := range []struct {
		name    string
		origin  string
		allowed bool
	}{
		{name: "same origin", origin: "https://server.example", allowed: true},
		{name: "configured ChatGPT origin", origin: "https://platform.openai.com", allowed: true},
		{name: "unconfigured loopback", origin: "http://127.0.0.1:3000", allowed: false},
		{name: "unconfigured origin", origin: "https://attacker.example", allowed: false},
	} {
		t.Run("mcp "+testCase.name, func(t *testing.T) {
			mcpRequest.Header.Set("Origin", testCase.origin)
			if got := validateMCPOrigin(mcpRequest, "https://server.example/mcp", []string{"https://platform.openai.com"}); got != testCase.allowed {
				t.Fatalf("validateMCPOrigin(%q) = %t, want %t", testCase.origin, got, testCase.allowed)
			}
		})
	}
}

func TestAPIConfigRejectsUnknownAndMisplacedSecurityFields(t *testing.T) {
	_, err := decodeSQLFiles([]byte(`{
		"endpoint": {
			"script": "./endpoint.js",
			"http": {"path":"/endpoint","access":"anonymous","allowedOrigns":[]}
		}
	}`), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `unsupported field "http"`) {
		t.Fatalf("unknown security field error = %v", err)
	}

	definitions, err := decodeSQLFiles([]byte(`{
		"endpoint": {
			"script": "./endpoint.js",
			"allowedOrigins": ["https://chatgpt.com"]
		}
	}`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := validateConfiguredAPIExtensions(definitions); err == nil || !strings.Contains(err.Error(), "MCP fields are only allowed") {
		t.Fatalf("misplaced security field error = %v", err)
	}
}

func TestOAuthScopeTokenValidation(t *testing.T) {
	for _, value := range []string{"stamps:read", "a!#$%&'()*+,-./:;<=>?@[]^_`{|}~"} {
		if !isValidOAuthScopeToken(value) {
			t.Fatalf("isValidOAuthScopeToken(%q) = false", value)
		}
	}
	for _, value := range []string{"", "stamps read", "quoted\"scope", `back\\slash`, "日本語"} {
		if isValidOAuthScopeToken(value) {
			t.Fatalf("isValidOAuthScopeToken(%q) = true", value)
		}
	}
}

func TestVPSAPIConfigurationLoads(t *testing.T) {
	t.Skip("VPS固有設定をNyanQL本体から分離しているため一時停止")
	apiPath := oauthTestAssetPath(t, "api.vps.json")
	loadResult, err := loadAPIConfigFile(apiPath)
	if err != nil {
		t.Fatalf("loadAPIConfigFile(%q): %v", apiPath, err)
	}
	serverConfig, exists := loadResult.Snapshot.Definitions["mcp"]
	if !exists || serverConfig.Transport != "streamable_http" || serverConfig.Path != "" || serverConfig.Resource != "" {
		t.Fatalf("VPS MCP configuration = %#v", serverConfig)
	}
	if len(serverConfig.Tools) != 1 || serverConfig.Tools[0].Name != "list_stamps" || serverConfig.Tools[0].API != "list_stamps" {
		t.Fatalf("VPS MCP tools = %#v", serverConfig.Tools)
	}
	if serverConfig.OAuth.AuthorizationServerMetadata != ".well-known/oauth-authorization-server" ||
		serverConfig.OAuth.ProtectedResourceMetadata != ".well-known/oauth-protected-resource/mcp" ||
		serverConfig.OAuth.VerifyAccess != "oauth/verify-access" {
		t.Fatalf("VPS MCP OAuth references = %#v", serverConfig.OAuth)
	}
	tool := loadResult.Snapshot.Definitions["list_stamps"]
	if tool.Script == "" || !reflect.DeepEqual(mcpRequiredScopes(tool.SecuritySchemes), []string{"stamps:read"}) {
		t.Fatalf("VPS MCP tool = %#v", tool)
	}
	verify := loadResult.Snapshot.Definitions["oauth/verify-access"]
	if !reflect.DeepEqual(verify.Scopes, []string{"stamps:read", "offline_access"}) {
		t.Fatalf("VPS verifyAccess scopes = %#v", verify.Scopes)
	}
}

func TestVPSServiceCanBindStandardHTTPSPort(t *testing.T) {
	t.Skip("VPS固有設定をNyanQL本体から分離しているため一時停止")
	servicePath := oauthTestAssetPath(t, "ansible", "templates", "nyanql.service.j2")
	contents, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatal(err)
	}
	service := string(contents)
	for _, required := range []string{
		"AmbientCapabilities=CAP_NET_BIND_SERVICE",
		"CapabilityBoundingSet=CAP_NET_BIND_SERVICE",
		"NoNewPrivileges=true",
	} {
		if !strings.Contains(service, required) {
			t.Fatalf("%s is missing %q", servicePath, required)
		}
	}
}

func TestVPSDeploymentUsesDomainCertificate(t *testing.T) {
	t.Skip("VPS固有設定をNyanQL本体から分離しているため一時停止")
	deployPath := oauthTestAssetPath(t, "ansible", "deploy.yml")
	deployContents, err := os.ReadFile(deployPath)
	if err != nil {
		t.Fatal(err)
	}
	deploy := string(deployContents)
	for _, required := range []string{
		`nyanql_public_hostname: "stamp.necomori.asia"`,
		`nyanql_public_origin: "https://{{ nyanql_public_hostname }}"`,
		"- --domains",
		`- "{{ nyanql_public_hostname }}"`,
		`- "{{ letsencrypt_cert_name }}"`,
	} {
		if !strings.Contains(deploy, required) {
			t.Fatalf("%s is missing %q", deployPath, required)
		}
	}
	for _, forbidden := range []string{"--ip-address", "preferred-profile", "shortlived"} {
		if strings.Contains(deploy, forbidden) {
			t.Fatalf("%s still contains obsolete IP certificate option %q", deployPath, forbidden)
		}
	}

	renewPath := oauthTestAssetPath(t, "ansible", "templates", "nyanql-certbot-renew.service.j2")
	renewContents, err := os.ReadFile(renewPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(renewContents), "renew --cert-name {{ letsencrypt_cert_name }} --quiet") {
		t.Fatalf("%s does not limit renewal to the configured domain certificate", renewPath)
	}

	hookPath := oauthTestAssetPath(t, "ansible", "templates", "install-certificate.sh.j2")
	hookContents, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hookContents), `expected_lineage="{{ letsencrypt_live_dir }}"`) {
		t.Fatalf("%s does not reject unrelated certificate lineages", hookPath)
	}
}

func TestVPSDeploymentAppliesRefreshMigrationOnlyWhenPending(t *testing.T) {
	t.Skip("OAuth運用資材をNyanQL本体から分離しているため一時停止")
	deployPath := oauthTestAssetPath(t, "ansible", "deploy.yml")
	contents, err := os.ReadFile(deployPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	applyMarker := "    - name: Apply OAuth migration 003"
	applyStart := strings.Index(text, applyMarker)
	if applyStart < 0 {
		t.Fatalf("%s does not define OAuth migration 003 deployment", deployPath)
	}
	applyBlock := text[applyStart:]
	if nextTask := strings.Index(applyBlock[len(applyMarker):], "\n    - name:"); nextTask >= 0 {
		applyBlock = applyBlock[:len(applyMarker)+nextTask]
	}
	for _, required := range []string{
		".read {{ nyanql_source_dir }}/sql/oauth/003_add_refresh_tokens.sql",
		`when: "'3' not in oauth_migration_versions.stdout_lines"`,
	} {
		if !strings.Contains(applyBlock, required) {
			t.Fatalf("OAuth migration 003 task is missing %q:\n%s", required, applyBlock)
		}
	}
}

func TestSQLAndMCPResponseSizeLimits(t *testing.T) {
	testDB := setTestSQLiteDB(t)
	rows, err := testDB.Query(`SELECT zeroblob(?) AS oversized`, defaultSQLJSONBytes+1)
	if err != nil {
		t.Fatal(err)
	}
	_, rowsErr := RowsToJSON(rows)
	closeErr := rows.Close()
	if rowsErr == nil || !strings.Contains(rowsErr.Error(), "maximum JSON size") {
		t.Fatalf("RowsToJSON oversized error = %v", rowsErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	recorder := httptest.NewRecorder()
	writeMCPResult(recorder, json.RawMessage(`"large"`), map[string]interface{}{
		"data": strings.Repeat("x", maxConfiguredHTTPResponseBytes+1),
	})
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("oversized MCP status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	response := decodeTestJSONObject(t, recorder.Body.Bytes())
	if response["error"].(map[string]interface{})["message"] != "Response is too large" {
		t.Fatalf("oversized MCP response = %#v", response)
	}
}

func TestOAuthCleanupRemovesExpiredStateAndInactiveClient(t *testing.T) {
	t.Skip("OAuth運用資材をNyanQL本体から分離しているため一時停止")
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	migrateOAuthTestDatabase(t, testDB)

	passwordHash := "$argon2id$v=19$m=65536,t=3,p=2$GbP1xKkH/FbDk3bytDlq1Q$1jcT6iSqZ9N0I3LuX7w/pGjJgWVCTbTr9WhK7r91gV8"
	if _, err := testDB.Exec(`INSERT INTO oauth_users(id, username, password_hash) VALUES (1, 'cleanup-user', ?)`, passwordHash); err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`INSERT INTO oauth_clients(client_id, client_name, token_endpoint_auth_method, grant_types, response_types, scope, created_at) VALUES ('cleanup-client', 'Cleanup', 'none', '["authorization_code","refresh_token"]', '["code"]', 'stamps:read offline_access', 1)`); err != nil {
		t.Fatal(err)
	}
	challenge := strings.Repeat("A", 43)
	if _, err := testDB.Exec(`INSERT INTO oauth_authorization_requests(request_hash, csrf_hash, client_id, redirect_uri, resource, scope, code_challenge, code_challenge_method, expires_at) VALUES (?, ?, 'cleanup-client', 'https://chatgpt.com/connector/oauth/cleanup', 'https://server.example/mcp', 'stamps:read', ?, 'S256', 1)`, strings.Repeat("a", 64), strings.Repeat("b", 64), challenge); err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`INSERT INTO oauth_authorization_codes(code_hash, user_id, client_id, redirect_uri, resource, scope, code_challenge, code_challenge_method, expires_at) VALUES (?, 1, 'cleanup-client', 'https://chatgpt.com/connector/oauth/cleanup', 'https://server.example/mcp', 'stamps:read', ?, 'S256', 1)`, strings.Repeat("c", 64), challenge); err != nil {
		t.Fatal(err)
	}
	refreshFamilyResult, err := testDB.Exec(`INSERT INTO oauth_refresh_token_families(user_id, client_id, resource, scope, expires_at, revoked_at) VALUES (1, 'cleanup-client', 'https://server.example/mcp', 'stamps:read offline_access', 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	refreshFamilyID, err := refreshFamilyResult.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`INSERT INTO oauth_refresh_tokens(token_hash, family_id, scope, expires_at, revoked_at) VALUES (?, ?, 'stamps:read offline_access', 1, 1)`, strings.Repeat("e", 64), refreshFamilyID); err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Exec(`INSERT INTO oauth_access_tokens(token_hash, user_id, client_id, resource, scope, expires_at, refresh_family_id) VALUES (?, 1, 'cleanup-client', 'https://server.example/mcp', 'stamps:read', 1, ?)`, strings.Repeat("d", 64), refreshFamilyID); err != nil {
		t.Fatal(err)
	}

	runtimeConfig := APIRuntimeConfig{
		Capabilities: []string{"sql"},
		SQLFiles: oauthTestSQLAssetPaths(t,
			"cleanup_authorization_requests.sql",
			"cleanup_authorization_codes.sql",
			"cleanup_access_tokens.sql",
			"cleanup_refresh_tokens.sql",
			"cleanup_refresh_token_families.sql",
			"cleanup_clients.sql",
		),
		Settings: map[string]interface{}{
			"retentionDays":       float64(7),
			"clientRetentionDays": float64(180),
		},
	}
	result, err := runScriptWithRuntimeWithSnapshot(
		newAPIConfigSnapshot(nil, "", [sha256.Size]byte{}),
		[]string{oauthTestAssetPath(t, "javascript", "oauth", "cleanup.js")},
		map[string]interface{}{},
		runtimeConfig,
		true,
	)
	if err != nil {
		t.Fatalf("OAuth cleanup: %v", err)
	}
	cleanupResult := decodeTestJSONObject(t, []byte(result))
	for _, key := range []string{"authorizationRequests", "authorizationCodes", "accessTokens", "refreshTokens", "refreshTokenFamilies", "clients"} {
		if cleanupResult[key] != float64(1) {
			t.Fatalf("cleanup result[%q] = %#v; result=%#v", key, cleanupResult[key], cleanupResult)
		}
	}
}

const (
	oauthIntegrationTestIssuer   = "https://server.example"
	oauthIntegrationTestResource = "https://server.example/mcp"
)

func newOAuthIntegrationTestSnapshot(t *testing.T, targetScript string) *APIConfigSnapshot {
	t.Helper()
	scopes := []interface{}{"stamps:read", "offline_access"}
	definitions := map[string]APIConfig{
		"oauth_protected_resource_metadata": {
			Script: oauthTestAssetPath(t, "javascript", "oauth", "protected_resource_metadata.js"),
			Runtime: APIRuntimeConfig{Settings: map[string]interface{}{
				"issuer":   oauthIntegrationTestIssuer,
				"resource": oauthIntegrationTestResource,
				"scopes":   scopes,
			}},
		},
		"oauth_authorization_server_metadata": {
			Script: oauthTestAssetPath(t, "javascript", "oauth", "authorization_server_metadata.js"),
			Runtime: APIRuntimeConfig{Settings: map[string]interface{}{
				"issuer":                oauthIntegrationTestIssuer,
				"authorizationEndpoint": oauthIntegrationTestIssuer + "/oauth/authorize",
				"tokenEndpoint":         oauthIntegrationTestIssuer + "/oauth/token",
				"registrationEndpoint":  oauthIntegrationTestIssuer + "/oauth/register",
				"revocationEndpoint":    oauthIntegrationTestIssuer + "/oauth/revoke",
				"scopes":                scopes,
			}},
		},
		"oauth_register": {
			Script: oauthTestAssetPath(t, "javascript", "oauth", "register.js"),
			Runtime: APIRuntimeConfig{
				Capabilities: []string{"sql", "crypto"},
				SQLFiles: oauthTestSQLAssetPaths(t,
					"insert_client.sql",
					"insert_client_redirect_uri.sql",
				),
				Settings: map[string]interface{}{
					"scopes":                 scopes,
					"redirectURIAllowlist":   []interface{}{"https://chatgpt.com/connector/oauth/integration-callback"},
					"allowLoopbackRedirects": false,
					"maxClients":             float64(1),
				},
			},
		},
		"oauth_authorize": {
			Script: oauthTestAssetPath(t, "javascript", "oauth", "authorize.js"),
			Runtime: APIRuntimeConfig{
				Capabilities: []string{"sql", "crypto", "password"},
				SQLFiles: oauthTestSQLAssetPaths(t,
					"select_client_redirect_uri.sql",
					"insert_authorization_request.sql",
					"select_authorization_request.sql",
					"consume_authorization_request.sql",
					"select_user_by_username.sql",
					"increment_authorization_attempt.sql",
					"upsert_consent.sql",
					"insert_authorization_code.sql",
				),
				Settings: map[string]interface{}{
					"resource":                oauthIntegrationTestResource,
					"authorizationEndpoint":   oauthIntegrationTestIssuer + "/oauth/authorize",
					"authorizationCookiePath": "/oauth/authorize",
					"scopes":                  scopes,
					"redirectURIAllowlist":    []interface{}{"https://chatgpt.com/connector/oauth/integration-callback"},
					"allowLoopbackRedirects":  false,
					"dummyPasswordHash":       "$argon2id$v=19$m=65536,t=3,p=2$GbP1xKkH/FbDk3bytDlq1Q$1jcT6iSqZ9N0I3LuX7w/pGjJgWVCTbTr9WhK7r91gV8",
				},
			},
		},
		"oauth_token": {
			Script: oauthTestAssetPath(t, "javascript", "oauth", "token.js"),
			Runtime: APIRuntimeConfig{
				Capabilities: []string{"sql", "crypto"},
				SQLFiles: oauthTestSQLAssetPaths(t,
					"select_authorization_code.sql",
					"consume_authorization_code.sql",
					"insert_access_token.sql",
					"insert_refresh_token_family.sql",
					"insert_refresh_token.sql",
					"lock_refresh_token.sql",
					"select_refresh_token.sql",
					"consume_refresh_token.sql",
					"revoke_refresh_token_family.sql",
					"revoke_refresh_tokens_in_family.sql",
					"revoke_access_tokens_in_refresh_family.sql",
				),
				Settings: map[string]interface{}{
					"resource":                    oauthIntegrationTestResource,
					"accessTokenLifetimeSeconds":  float64(3600),
					"refreshTokenLifetimeSeconds": float64(2592000),
				},
			},
		},
		"oauth_revoke": {
			Script: oauthTestAssetPath(t, "javascript", "oauth", "revoke.js"),
			Runtime: APIRuntimeConfig{
				Capabilities: []string{"sql", "crypto"},
				SQLFiles: oauthTestSQLAssetPaths(t,
					"revoke_access_token.sql",
					"select_refresh_token.sql",
					"revoke_refresh_token_family.sql",
					"revoke_refresh_tokens_in_family.sql",
					"revoke_access_tokens_in_refresh_family.sql",
				),
			},
		},
		"oauth_verify_access": {
			Script: oauthTestAssetPath(t, "javascript", "oauth", "verify_access.js"),
			Runtime: APIRuntimeConfig{
				Capabilities: []string{"sql", "crypto"},
				SQLFiles:     oauthTestSQLAssetPaths(t, "select_access_token.sql"),
				Settings: map[string]interface{}{
					"resource":                  oauthIntegrationTestResource,
					"protectedResourceMetadata": oauthIntegrationTestIssuer + "/.well-known/oauth-protected-resource/mcp",
				},
			},
		},
		"oauth_e2e_target": {
			Script:      targetScript,
			Description: "OAuth integration target",
		},
	}
	readOnly := true
	destructive := false
	openWorld := false
	definitions["server_mcp_http"] = APIConfig{
		Type:             apiTypeMCP,
		Path:             "/mcp",
		Transport:        "streamable_http",
		ProtocolVersions: []string{mcpProtocolVersion20251125},
		Resource:         oauthIntegrationTestResource,
		Guard:            MCPGuardConfig{API: "oauth_verify_access"},
		Tools: []MCPToolConfig{{
			Name:        "oauth_e2e",
			API:         "oauth_e2e_target",
			Title:       "OAuth E2E",
			Description: "OAuth SQLite integration target",
			SecuritySchemes: []MCPSecurityScheme{{
				Type:   "oauth2",
				Scopes: []string{"stamps:read"},
			}},
			Annotations: MCPToolAnnotations{ReadOnlyHint: &readOnly, DestructiveHint: &destructive, OpenWorldHint: &openWorld},
		}},
	}
	return newAPIConfigSnapshot(definitions, "", [sha256.Size]byte{})
}

func oauthTestAssetPath(t *testing.T, elements ...string) string {
	t.Helper()
	pathValue, err := filepath.Abs(filepath.Join(elements...))
	if err != nil {
		t.Fatalf("resolve OAuth test asset %v: %v", elements, err)
	}
	if info, err := os.Stat(pathValue); err != nil || info.IsDir() {
		t.Fatalf("OAuth test asset %q is unavailable: info=%#v error=%v", pathValue, info, err)
	}
	return pathValue
}

func oauthTestSQLAssetPaths(t *testing.T, names ...string) []string {
	t.Helper()
	paths := make([]string, len(names))
	for index, name := range names {
		paths[index] = oauthTestAssetPath(t, "sql", "oauth", name)
	}
	return paths
}

func seedOAuthRefreshTokenTestRecord(t *testing.T, testDB *sql.DB, clientID, label string, expiresAt int64) (string, int64, int64) {
	t.Helper()
	result, err := testDB.Exec(`
		INSERT INTO oauth_refresh_token_families(user_id, client_id, resource, scope, expires_at)
		VALUES (1, ?, ?, 'stamps:read offline_access', ?)`, clientID, oauthIntegrationTestResource, expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	familyID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	refreshToken := "nyan_rt_test_" + label + "_" + strings.Repeat("R", 48)
	result, err = testDB.Exec(`
		INSERT INTO oauth_refresh_tokens(token_hash, family_id, scope, expires_at)
		VALUES (?, ?, 'stamps:read offline_access', ?)`, sha256Hash(refreshToken), familyID, expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	refreshTokenID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return refreshToken, familyID, refreshTokenID
}

func migrateOAuthTestDatabase(t *testing.T, testDB *sql.DB) {
	t.Helper()
	migrationPattern, err := filepath.Abs(filepath.Join("sql", "oauth", "[0-9][0-9][0-9]_*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	migrationPaths, err := filepath.Glob(migrationPattern)
	if err != nil || len(migrationPaths) == 0 {
		t.Fatalf("find OAuth migrations %q: paths=%v error=%v", migrationPattern, migrationPaths, err)
	}
	for _, migrationPath := range migrationPaths {
		migration, err := os.ReadFile(migrationPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := testDB.Exec(string(migration)); err != nil {
			t.Fatalf("apply OAuth migration %s: %v", migrationPath, err)
		}
	}
	var latestVersion int
	if err := testDB.QueryRow(`SELECT MAX(version) FROM oauth_schema_migrations`).Scan(&latestVersion); err != nil || latestVersion != 3 {
		t.Fatalf("OAuth schema version = %d, want 3; error=%v", latestVersion, err)
	}
}

func performOAuthTestHTTPRequest(t *testing.T, method, target, contentType, body string, configure func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if configure != nil {
		configure(req)
	}
	rec := httptest.NewRecorder()
	unifiedHandler(rec, req)
	return rec
}

func performOAuthTestMCPRequest(t *testing.T, body, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	unifiedHandler(rec, req)
	return rec
}

func extractTestHTMLInputValue(t *testing.T, document, name string) string {
	t.Helper()
	marker := `name="` + name + `" value="`
	start := strings.Index(document, marker)
	if start < 0 {
		t.Fatalf("HTML input %q not found in %q", name, document)
	}
	start += len(marker)
	end := strings.Index(document[start:], `"`)
	if end < 0 {
		t.Fatalf("HTML input %q has no closing quote in %q", name, document)
	}
	return document[start : start+end]
}

func performTestMCPRequest(t *testing.T, snapshot *APIConfigSnapshot, serverConfig APIConfig, body, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	return performTestMCPRequestWithProtocol(t, snapshot, serverConfig, body, authorization, mcpProtocolVersion20251125)
}

func performTestMCPRequestWithProtocol(t *testing.T, snapshot *APIConfigSnapshot, serverConfig APIConfig, body, authorization, protocolVersion string) *httptest.ResponseRecorder {
	t.Helper()
	if len(serverConfig.ProtocolVersions) == 0 {
		serverConfig.ProtocolVersions = []string{mcpProtocolVersion20251125}
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	handleMCPRequestWithSnapshot(snapshot, rec, req, "test_mcp", serverConfig)
	return rec
}

func decodeTestJSONObject(t *testing.T, data []byte) map[string]interface{} {
	t.Helper()
	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decode JSON object %q: %v", string(data), err)
	}
	return result
}

func resetJavascriptInclude(t *testing.T) {
	t.Helper()
	oldIncludes := config.JavascriptInclude
	config.JavascriptInclude = nil
	t.Cleanup(func() {
		config.JavascriptInclude = oldIncludes
	})
}

func writeTestScript(t *testing.T, content string) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "check.js")
	if err := os.WriteFile(scriptPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newWebSocketRuntimeTestServer(t *testing.T) (string, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	connected := make(chan struct{}, 4)
	disconnected := make(chan struct{}, 4)
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		connected <- struct{}{}
		defer func() {
			_ = conn.Close()
			disconnected <- struct{}{}
		}()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http"), connected, disconnected
}

func waitForSignal(t *testing.T, signal <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitForCondition(t *testing.T, label string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

func setTestSQLFiles(t *testing.T, files map[string]APIConfig) {
	t.Helper()
	oldFiles := currentSQLFiles()
	setSQLFiles(files)
	t.Cleanup(func() {
		setSQLFiles(oldFiles)
	})
}

func loadTestAPIConfig(t *testing.T, path string) *apiConfigLoadResult {
	t.Helper()
	result, err := loadAPIConfigFile(path)
	if err != nil {
		t.Fatalf("loadAPIConfigFile() error = %v", err)
	}
	return result
}

func setTestAPISnapshot(t *testing.T, snapshot *APIConfigSnapshot) {
	t.Helper()
	oldSnapshot := currentAPISnapshot()
	oldBackgroundRuntimes := backgroundRuntimes
	backgroundRuntimes = nil
	setAPISnapshot(snapshot)
	t.Cleanup(func() {
		setAPISnapshot(oldSnapshot)
		backgroundRuntimes = oldBackgroundRuntimes
	})
}

func setTestSQLiteDB(t *testing.T) *sql.DB {
	t.Helper()
	oldDB := db
	oldDBType := dbType
	testDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	testDB.SetMaxOpenConns(1)
	if err := testDB.Ping(); err != nil {
		_ = testDB.Close()
		t.Fatal(err)
	}
	db = testDB
	dbType = "sqlite3"
	t.Cleanup(func() {
		_ = testDB.Close()
		db = oldDB
		dbType = oldDBType
	})
	return testDB
}

func TestParamCheckRejectionPreservesResultAndError(t *testing.T) {
	for _, route := range []string{"http", "root", "jsonrpc", "nyanCallMe", "websocket", "mcp_http", "mcp_stdio"} {
		for _, checkOnly := range []bool{false, true} {
			for _, test := range []struct {
				name, response, want string
				status               int
				jsonString           bool
			}{
				{"both", `{"success":false,"status":403,"result":{"contactAdmin":true},"error":{"code":"DISABLED","message":"disabled"}}`, `{"success":false,"status":403,"result":{"contactAdmin":true},"error":{"code":"DISABLED","message":"disabled"}}`, 403, false},
				{"result_only", `{"success":false,"status":403,"result":["id","name"]}`, `{"success":false,"status":403,"result":["id","name"],"error":"Request check failed"}`, 403, true},
				{"error_only", `{"success":false,"status":403,"error":"denied"}`, `{"success":false,"status":403,"error":"denied"}`, 403, false},
				{"null", `{"success":false,"status":403,"result":null,"error":null}`, `{"success":false,"status":403,"result":null,"error":"Request check failed"}`, 403, false},
				{"false_and_empty", `{"success":false,"status":403,"result":false,"error":""}`, `{"success":false,"status":403,"result":false,"error":""}`, 403, true},
				{"returned_500", `{"success":false,"status":500,"result":{"retryable":true},"error":{"message":"unavailable"}}`, `{"success":false,"status":500,"result":{"retryable":true},"error":{"message":"unavailable"}}`, 500, false},
			} {
				t.Run(fmt.Sprintf("%s/checkOnly=%t/%s", route, checkOnly, test.name), func(t *testing.T) {
					resetJavascriptInclude(t)
					setTestSQLiteDB(t)
					oldHub := hub
					hub = NewHub()
					t.Cleanup(func() { hub = oldHub })
					dir := t.TempDir()
					mark := func(stage string) string {
						return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q);`, filepath.Join(dir, stage))
					}
					check := "(" + test.response + ");"
					if test.jsonString {
						check = fmt.Sprintf("%q;", test.response)
					}
					setTestSQLFiles(t, map[string]APIConfig{
						"target": {ParamCheck: writeTestScript(t, mark("param")+check), Script: writeTestScript(t, mark("body")+`({success:true});`), OutCheck: writeTestScript(t, mark("out")+`({success:true,status:200});`), Push: "events"},
						"events": {Script: writeTestScript(t, mark("push")+`({success:true});`)},
					})
					params := map[string]interface{}{"api": "target"}
					if checkOnly {
						params["nyan_mode"] = "checkOnly"
					}
					args, _ := json.Marshal(params)
					var response map[string]interface{}
					switch route {
					case "http", "root", "jsonrpc":
						path := "/target"
						if route == "root" {
							path = "/"
						}
						body := args
						if route == "jsonrpc" {
							path = "/nyan-rpc"
							body, _ = json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": "target", "params": params})
						}
						r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
						r.Header.Set("Content-Type", "application/json")
						r.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
						w := httptest.NewRecorder()
						if route == "jsonrpc" {
							handleJSONRPC(w, r)
						} else {
							unifiedHandler(w, r)
						}
						response = decodeTestJSONObject(t, w.Body.Bytes())
						wantStatus := test.status
						if route == "jsonrpc" {
							wantStatus = 400
							failure := response["error"].(map[string]interface{})
							data := failure["data"].(map[string]interface{})
							if failure["code"] != float64(-32602) || data["message"] != "Request check failed" {
								t.Fatalf("RPC contract changed: %#v", response)
							}
							original := decodeTestJSONObject(t, []byte(test.response))
							if !reflect.DeepEqual(data["detail"], original["error"]) {
								t.Fatalf("RPC detail changed: %#v", data)
							}
							response = data["checkResult"].(map[string]interface{})
						}
						if w.Code != wantStatus {
							t.Fatalf("HTTP %d want %d: %s", w.Code, wantStatus, w.Body.String())
						}
					case "nyanCallMe":
						vm := goja.New()
						registerNyanFuncs(vm, currentAPISnapshot(), nil, nil)
						value, err := vm.RunString("JSON.stringify(nyanCallMe(" + string(args) + "));")
						if err != nil {
							t.Fatalf("valid rejection became an exception: %v", err)
						}
						response = decodeTestJSONObject(t, []byte(value.String()))
					case "websocket":
						r := httptest.NewRequest(http.MethodGet, "/channel", nil)
						r.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
						response = decodeTestJSONObject(t, executeWebSocketAPIMessage(r, args))
					case "mcp_http", "mcp_stdio":
						server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "target"}}}
						message, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]interface{}{"name": "target", "arguments": params}})
						if route == "mcp_http" {
							w := performTestMCPRequest(t, currentAPISnapshot(), server, string(message), "")
							response = decodeTestJSONObject(t, w.Body.Bytes())
						} else {
							server.Transport = "stdio"
							state := mcpStdioReady
							response, _ = handleMCPStdioMessage(currentAPISnapshot(), "test_mcp", server, &state, message)
						}
						tool := response["result"].(map[string]interface{})
						if tool["isError"] != true {
							t.Fatalf("MCP rejection not marked as error: %#v", tool)
						}
						response = tool["structuredContent"].(map[string]interface{})
					}
					if want := decodeTestJSONObject(t, []byte(test.want)); !reflect.DeepEqual(response, want) {
						t.Fatalf("response=%#v want %#v", response, want)
					}
					for stage, want := range map[string]bool{"param": true, "body": false, "out": false, "push": false} {
						_, err := os.Stat(filepath.Join(dir, stage))
						if err != nil && !os.IsNotExist(err) {
							t.Fatal(err)
						}
						if (err == nil) != want {
							t.Fatalf("stage %s executed=%t want %t", stage, err == nil, want)
						}
					}
				})
			}
		}
	}
}

func TestParamCheckExceptionRemainsException(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLFiles(t, map[string]APIConfig{"target": {ParamCheck: writeTestScript(t, `throw new Error("check exploded");`)}})
	vm := goja.New()
	registerNyanFuncs(vm, currentAPISnapshot(), nil, nil)
	v, err := vm.RunString(`let caught=false;try{nyanCallMe({api:"target"});}catch(e){caught=String(e).includes("check exploded");}caught;`)
	if err != nil || !v.ToBoolean() {
		t.Fatalf("check exception not caught: %v %v", v, err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/target", nil)
	handleRequest(w, r)
	response := decodeTestJSONObject(t, w.Body.Bytes())
	if w.Code != 500 || response["success"] != false || response["error"] == nil {
		t.Fatalf("exception response: %d %s", w.Code, w.Body.String())
	}
	if _, exists := response["result"]; exists {
		t.Fatal("execution exception acquired a result")
	}
}

func TestCheckOnlyRunsOnlyParamCheck(t *testing.T) {
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })
	for _, route := range []string{"http", "jsonrpc", "nyanCallMe", "websocket", "mcp_http", "mcp_stdio"} {
		for _, checkField := range []string{"paramCheck", "check", "missing"} {
			for _, bodyType := range []string{"script", "sql"} {
				t.Run(route+"/"+checkField+"/"+bodyType, func(t *testing.T) {
					resetJavascriptInclude(t)
					testDB := setTestSQLiteDB(t)
					if _, err := testDB.Exec(`CREATE TABLE executed (value INTEGER);`); err != nil {
						t.Fatal(err)
					}
					dir := t.TempDir()
					marker := func(stage string) string {
						return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("executed"), %q);`, filepath.Join(dir, stage))
					}
					const allow = `({success:true,status:200,result:{checked:true}});`
					target := APIConfig{
						OutCheck: writeTestScript(t, marker("out")+allow),
						Push:     "events",
					}
					switch checkField {
					case "paramCheck":
						target.ParamCheck = writeTestScript(t, marker("param")+allow)
					case "check":
						target.Check = writeTestScript(t, marker("param")+allow)
					}
					if bodyType == "script" {
						target.Script = writeTestScript(t, marker("body")+`({success:true,status:200});`)
					} else {
						target.SQL = []string{filepath.Join(dir, "run.sql")}
						writeTestFile(t, target.SQL[0], `INSERT INTO executed (value) VALUES (1) RETURNING value;`)
					}
					setTestSQLFiles(t, map[string]APIConfig{
						"target": target,
						"events": {
							ParamCheck: writeTestScript(t, marker("push_param")+allow),
							Script:     writeTestScript(t, marker("push_body")+allow),
							OutCheck:   writeTestScript(t, marker("push_out")+allow),
						},
					})
					var response map[string]interface{}
					var callErr error
					switch route {
					case "http", "jsonrpc":
						request := httptest.NewRequest(http.MethodGet, "/target?nyan_mode=checkOnly", nil)
						if route == "jsonrpc" {
							request = httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","method":"target","params":{"nyan_mode":"checkOnly"},"id":1}`))
							request.Header.Set("Content-Type", "application/json")
						}
						request.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
						recorder := httptest.NewRecorder()
						if route == "jsonrpc" {
							handleJSONRPC(recorder, request)
						} else {
							unifiedHandler(recorder, request)
						}
						response = decodeTestJSONObject(t, recorder.Body.Bytes())
						if route == "jsonrpc" && response["error"] == nil {
							response = response["result"].(map[string]interface{})
						}
					case "nyanCallMe":
						vm := goja.New()
						registerNyanFuncs(vm, currentAPISnapshot(), map[string]interface{}{}, nil)
						value, err := vm.RunString(`JSON.stringify(nyanCallMe({api:"target",nyan_mode:"checkOnly"}));`)
						callErr = err
						if err == nil {
							response = decodeTestJSONObject(t, []byte(value.String()))
						}
					case "websocket":
						request := httptest.NewRequest(http.MethodGet, "/events", nil)
						request.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
						response = decodeTestJSONObject(t, executeWebSocketAPIMessage(request, []byte(`{"api":"target","nyan_mode":"checkOnly"}`)))
					case "mcp_http", "mcp_stdio":
						server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "target"}}}
						message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"target","arguments":{"nyan_mode":"checkOnly"}}}`
						if route == "mcp_stdio" {
							server.Transport = "stdio"
							state := mcpStdioReady
							response, _ = handleMCPStdioMessage(currentAPISnapshot(), "test_mcp", server, &state, []byte(message))
						} else {
							rec := performTestMCPRequest(t, currentAPISnapshot(), server, message, "")
							response = decodeTestJSONObject(t, rec.Body.Bytes())
						}
						result := response["result"].(map[string]interface{})
						if result["isError"] == true {
							callErr = fmt.Errorf("MCP Tool error: %v", result)
						} else {
							response = result["structuredContent"].(map[string]interface{})
						}
					}
					if checkField == "missing" {
						if callErr == nil && response["error"] == nil && response["success"] != false {
							t.Errorf("missing paramCheck did not return an error: %#v", response)
						}
					} else if callErr != nil || !reflect.DeepEqual(response, decodeTestJSONObject(t, []byte(`{"success":true,"status":200,"result":{"checked":true}}`))) {
						t.Errorf("checkOnly did not return the paramCheck result: response=%#v, err=%v", response, callErr)
					}
					for _, stage := range []string{"param", "body", "out", "push_param", "push_body", "push_out"} {
						_, err := os.Stat(filepath.Join(dir, stage))
						if err != nil && !os.IsNotExist(err) {
							t.Fatal(err)
						}
						want := stage == "param" && checkField != "missing"
						if (err == nil) != want {
							t.Errorf("%s executed=%v, want %v", stage, err == nil, want)
						}
					}
					var count int
					if err := testDB.QueryRow(`SELECT COUNT(*) FROM executed;`).Scan(&count); err != nil || count != 0 {
						t.Errorf("SQL body executed: row count=%d, err=%v", count, err)
					}
				})
			}
		}
	}
}

// A real WebSocket over net.Pipe makes backpressure deterministic: writes
// cannot finish until the peer reads, regardless of OS socket buffer sizes.
type hubTestConn struct {
	net.Conn
	writes chan struct{}
}

func (c *hubTestConn) Write(data []byte) (int, error) {
	select {
	case c.writes <- struct{}{}:
	default:
	}
	return c.Conn.Write(data)
}

type hubTestResponseWriter struct {
	*httptest.ResponseRecorder
	conn   net.Conn
	reader *bufio.Reader
}

func (w *hubTestResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(w.reader, bufio.NewWriter(w.conn)), nil
}

func newHubTestPair(t *testing.T) (*websocket.Conn, *websocket.Conn, <-chan struct{}) {
	t.Helper()
	local, remote := net.Pipe()
	observed := &hubTestConn{Conn: local, writes: make(chan struct{}, 1)}
	t.Cleanup(func() { local.Close(); remote.Close() })
	_ = local.SetDeadline(time.Now().Add(3 * time.Second))
	_ = remote.SetDeadline(time.Now().Add(3 * time.Second))
	type accepted struct {
		conn *websocket.Conn
		err  error
	}
	peerReady := make(chan accepted, 1)
	go func() {
		reader := bufio.NewReader(observed)
		request, err := http.ReadRequest(reader)
		if err != nil {
			peerReady <- accepted{err: err}
			return
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(&hubTestResponseWriter{httptest.NewRecorder(), observed, reader}, request, nil)
		peerReady <- accepted{conn, err}
	}()
	address, _ := url.Parse("ws://hub.test/events")
	connection, _, err := websocket.NewClient(remote, address, nil, 1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	peer := <-peerReady
	if peer.err != nil {
		t.Fatal(peer.err)
	}
	_ = local.SetDeadline(time.Time{})
	_ = remote.SetDeadline(time.Time{})
	<-observed.writes // discard the opening handshake notification
	return peer.conn, connection, observed.writes
}

func assertHubDelivery(t *testing.T, send func(), peers []*websocket.Conn, want string) {
	t.Helper()
	type frame struct {
		kind int
		data []byte
		err  error
	}
	frames := make(chan frame, len(peers))
	for _, peer := range peers {
		go func(conn *websocket.Conn) {
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			kind, data, err := conn.ReadMessage()
			frames <- frame{kind, data, err}
		}(peer)
	}
	done := make(chan struct{})
	go func() { defer close(done); send() }()
	for range peers {
		got := <-frames
		if got.err != nil || got.kind != websocket.TextMessage || string(got.data) != want {
			t.Fatalf("frame=%q type=%d err=%v, want %q", got.data, got.kind, got.err, want)
		}
	}
	waitForSignal(t, done, "Hub delivery completion")
}

func TestHubFailedConnectionRemovalAndReconnect(t *testing.T) {
	h := NewHub()
	old, _, _ := newHubTestPair(t)
	a, pa, _ := newHubTestPair(t)
	c, pc, _ := newHubTestPair(t)
	replacement, pr, _ := newHubTestPair(t)
	for _, conn := range []*websocket.Conn{old, a, c, replacement} {
		h.AddClient("events", conn)
	}
	h.AddClient("other", old)
	_ = old.Close()
	assertHubDelivery(t, func() { h.Broadcast("events", []byte("first")) }, []*websocket.Conn{pa, pc, pr}, "first")
	h.mu.Lock()
	_, oldPresent := h.connections[old]
	_, otherPresent := h.clients["other"]
	remaining := len(h.clients["events"])
	h.mu.Unlock()
	if oldPresent || otherPresent || remaining != 3 {
		t.Fatalf("failed connection retained: old=%v other=%v remaining=%d", oldPresent, otherPresent, remaining)
	}
	// The old read loop may finish after the replacement has been registered.
	h.RemoveClient("events", old)
	h.RemoveClient("events", a)
	assertHubDelivery(t, func() { h.Broadcast("events", []byte("second")) }, []*websocket.Conn{pc, pr}, "second")
	h.RemoveClient("events", c)
	assertHubDelivery(t, func() { h.Broadcast("events", []byte("third")) }, []*websocket.Conn{pr}, "third")
	h.RemoveClient("events", replacement)
	h.RemoveClient("events", replacement)
	if len(h.clients) != 0 || len(h.connections) != 0 {
		t.Fatal("last subscriber was not removed")
	}
	if err := h.Send(replacement, []byte("late")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("late reply error=%v", err)
	}
}

func TestHubBlockedWriteDoesNotHoldRegistryLock(t *testing.T) {
	h := NewHub()
	slow, _, writes := newHubTestPair(t)
	fast, peer, _ := newHubTestPair(t)
	newcomer, _, _ := newHubTestPair(t)
	h.AddClient("slow", slow)
	h.AddClient("fast", fast)
	done := make(chan struct{})
	go func() { defer close(done); h.Broadcast("slow", []byte("blocked")) }()
	waitForSignal(t, writes, "blocked write started")
	changed := make(chan struct{})
	go func() { defer close(changed); h.AddClient("new", newcomer); h.RemoveClient("new", newcomer) }()
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("registration waited for an unrelated write")
	}
	assertHubDelivery(t, func() { h.Broadcast("fast", []byte("push")) }, []*websocket.Conn{peer}, "push")
	assertHubDelivery(t, func() {
		if err := h.Send(fast, []byte("reply")); err != nil {
			t.Error(err)
		}
	}, []*websocket.Conn{peer}, "reply")
	// Unregistering must also interrupt the pending write without waiting for
	// its per-connection write lock or for the five-second deadline.
	removed := make(chan struct{})
	go func() { defer close(removed); h.RemoveClient("slow", slow) }()
	select {
	case <-removed:
	case <-time.After(time.Second):
		t.Fatal("removal waited for the blocked write")
	}
	waitForSignal(t, done, "blocked write interrupted")
}

func TestHubWriteTimeoutRemovesOnlyFailedConnection(t *testing.T) {
	for _, mode := range []string{"reply", "push"} {
		t.Run(mode, func(t *testing.T) {
			h := NewHub()
			h.writeTimeout = 50 * time.Millisecond
			slow, slowPeer, _ := newHubTestPair(t)
			fast, fastPeer, _ := newHubTestPair(t)
			h.AddClient("events", slow)
			h.AddClient("events", fast)
			if mode == "reply" {
				err := h.Send(slow, []byte("blocked"))
				var netErr net.Error
				if !errors.As(err, &netErr) || !netErr.Timeout() {
					t.Fatalf("write did not time out: %v", err)
				}
			} else {
				assertHubDelivery(t, func() { h.Broadcast("events", []byte("broadcast")) }, []*websocket.Conn{fastPeer}, "broadcast")
			}
			if len(h.connections) != 1 || len(h.clients["events"]) != 1 || h.connections[slow] != nil {
				t.Fatal("timeout removed healthy peer or retained failed peer")
			}
			_ = slowPeer.SetReadDeadline(time.Now().Add(time.Second))
			_, _, readErr := slowPeer.ReadMessage()
			var timeout net.Error
			if readErr == nil || (errors.As(readErr, &timeout) && timeout.Timeout()) {
				t.Fatalf("timed-out connection was not closed: %v", readErr)
			}
			assertHubDelivery(t, func() { h.Broadcast("events", []byte("next")) }, []*websocket.Conn{fastPeer}, "next")
		})
	}
}

func TestHubConcurrentRepliesPushAndSubscriptions(t *testing.T) {
	h := NewHub()
	conn, peer, _ := newHubTestPair(t)
	h.AddClient("a", conn)
	h.AddClient("b", conn)
	const count = 20
	var workers sync.WaitGroup
	errorsFound := make(chan error, count)
	for _, kind := range []string{"reply", "a", "b"} {
		workers.Add(1)
		go func(kind string) {
			defer workers.Done()
			for i := 0; i < count; i++ {
				if kind == "reply" {
					if err := h.Send(conn, []byte(kind)); err != nil {
						errorsFound <- err
					}
				} else {
					h.Broadcast(kind, []byte(kind))
				}
			}
		}(kind)
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for i := 0; i < count; i++ {
			h.AddClient("temporary", conn)
			h.RemoveClient("temporary", conn)
		}
	}()
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	counts := map[string]int{}
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i := 0; i < 3*count; i++ {
		kind, data, err := peer.ReadMessage()
		if err != nil || kind != websocket.TextMessage {
			t.Fatalf("concurrent write failed: type=%d err=%v", kind, err)
		}
		counts[string(data)]++
	}
	waitForSignal(t, done, "concurrent Hub operations")
	close(errorsFound)
	for err := range errorsFound {
		t.Error(err)
	}
	for _, kind := range []string{"reply", "a", "b"} {
		if counts[kind] != count {
			t.Fatalf("lost or duplicated frames: %v", counts)
		}
	}
	if len(h.connections) != 1 || len(h.clients) != 2 {
		t.Fatalf("subscription changes damaged the registry: %v", h.clients)
	}
	assertHubDelivery(t, func() { h.Broadcast("a", []byte("complete")) }, []*websocket.Conn{peer}, "complete")
}

func TestPushSourceResultAcrossTransports(t *testing.T) {
	for _, route := range []string{"http", "root", "jsonrpc", "websocket", "nyanCallMe", "mcp_http", "mcp_stdio"} {
		for _, test := range []struct {
			name, body string
			status     int
			push       bool
		}{
			{"ok", `{"success":true,"status":200}`, 200, true},
			{"created", `{"status":201}`, 201, true},
			{"redirect", `{"status":302}`, 302, true},
			{"upper_success", `{"status":399}`, 399, true},
			{"bad_request", `{"status":400}`, 400, false},
			{"conflict", `{"success":false,"status":409}`, 409, false},
			{"server_error", `{"status":500}`, 500, false},
			{"unavailable", `{"success":true,"status":503}`, 503, false},
			{"false_with_ok", `{"success":false,"status":200}`, 200, false},
			{"false_without_status", `{"success":false}`, 200, false},
			{"missing_fields", `{"items":[1,2]}`, 200, true},
			{"nested_failure", `{"result":{"success":false,"status":503}}`, 200, true},
			{"string_false", `{"success":"false"}`, 200, true},
			{"plain_text", `plain text`, 200, true},
		} {
			if test.name == "plain_text" && (route == "jsonrpc" || strings.HasPrefix(route, "mcp_")) {
				continue
			}
			t.Run(route+"/"+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				dir := t.TempDir()
				mark := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode((nyanGetFile(%q)||"")+"x"),%q);`, filepath.Join(dir, stage), filepath.Join(dir, stage))
				}
				const allow = `({success:true,status:200});`
				// An error notification from the Push target is intentional: only
				// the originating API result controls whether to start the Push.
				const outputAllow = `({success:true,status:201,result:"check result must not replace body"});`
				const pushed = `{"success":false,"status":503,"result":"notification"}`
				setTestSQLFiles(t, map[string]APIConfig{
					"origin": {ParamCheck: writeTestScript(t, mark("input")+allow), Script: writeTestScript(t, mark("body")+fmt.Sprintf(`%q;`, test.body)), OutCheck: writeTestScript(t, mark("output")+fmt.Sprintf(`if(nyanAllParams.nyan_output.body!==%q || nyanAllParams.nyan_output.status!==%d || nyanAllParams.nyan_output_status!==%d) throw new Error("source result changed");`, test.body, test.status, test.status)+outputAllow), Push: "events"},
					"events": {ParamCheck: writeTestScript(t, mark("push_input")+allow), Script: writeTestScript(t, mark("push_body")+fmt.Sprintf(`%q;`, pushed)), OutCheck: writeTestScript(t, mark("push_output")+`if(nyanAllParams.nyan_output.status!==503 || nyanAllParams.nyan_output_status!==503) throw new Error("wrong Push output status");`+outputAllow)},
				})
				conn, testHub := newPushCheckSubscriber(t, "events")
				var body string
				switch route {
				case "http", "root", "jsonrpc":
					path := "/origin"
					if route == "root" {
						path = "/?api=origin"
					}
					req := httptest.NewRequest(http.MethodGet, path, nil)
					if route == "jsonrpc" {
						req = httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"origin","params":{}}`))
					}
					rec := httptest.NewRecorder()
					if route == "jsonrpc" {
						handleJSONRPC(rec, req)
					} else {
						handleRequest(rec, req)
					}
					body = rec.Body.String()
					if route == "jsonrpc" {
						want := decodeTestJSONObject(t, []byte(test.body))
						delete(want, "status")
						if rec.Code != test.status || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(body))["result"], want) {
							t.Fatalf("RPC response changed: status=%d body=%s", rec.Code, body)
						}
					} else if rec.Code != test.status || body != test.body {
						t.Fatalf("HTTP response changed: status=%d body=%s", rec.Code, body)
					}
				case "websocket":
					req := httptest.NewRequest(http.MethodGet, "/events", nil)
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					body = string(executeWebSocketAPIMessage(req, []byte(`{"api":"origin"}`)))
					if body != test.body {
						t.Fatalf("WebSocket response changed: %s", body)
					}
				case "nyanCallMe":
					vm := goja.New()
					registerNyanFuncs(vm, currentAPISnapshot(), map[string]interface{}{}, nil)
					value, err := vm.RunString(`const result=nyanCallMe({api:"origin"}); typeof result === "string" ? result : JSON.stringify(result);`)
					if err != nil {
						t.Fatal(err)
					}
					body = value.String()
					if test.name == "plain_text" {
						if body != test.body {
							t.Fatalf("internal response changed: %s", body)
						}
					} else if !reflect.DeepEqual(decodeTestJSONObject(t, []byte(body)), decodeTestJSONObject(t, []byte(test.body))) {
						t.Fatalf("internal response changed: %s", body)
					}
				case "mcp_http", "mcp_stdio":
					server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "origin"}}}
					message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"origin","arguments":{}}}`
					var response map[string]interface{}
					if route == "mcp_stdio" {
						server.Transport = "stdio"
						state := mcpStdioReady
						response, _ = handleMCPStdioMessage(currentAPISnapshot(), "mcp", server, &state, []byte(message))
					} else {
						rec := performTestMCPRequest(t, currentAPISnapshot(), server, message, "")
						response = decodeTestJSONObject(t, rec.Body.Bytes())
					}
					result := response["result"].(map[string]interface{})
					if !reflect.DeepEqual(result["structuredContent"], decodeTestJSONObject(t, []byte(test.body))) {
						t.Fatalf("MCP response changed: %v", result)
					}
					wantError := decodeTestJSONObject(t, []byte(test.body))["success"] == false
					if (result["isError"] == true) != wantError {
						t.Fatalf("MCP error flag does not match original result: %v", result)
					}
				}
				for _, stage := range []string{"input", "body", "output", "push_input", "push_body", "push_output"} {
					data, err := os.ReadFile(filepath.Join(dir, stage))
					want := !strings.HasPrefix(stage, "push_") || test.push
					if want {
						if err != nil || string(data) != "x" {
							t.Errorf("%s must run once: %q %v", stage, data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Errorf("%s ran on failed source: %q %v", stage, data, err)
					}
				}
				// Broadcast is synchronous. A sentinel proves there was no unwanted
				// or duplicate frame, without relying on a short receive timeout.
				testHub.Broadcast("events", []byte("complete"))
				if test.push {
					assertPushCheckFrame(t, conn, pushed)
				}
				assertPushCheckFrame(t, conn, "complete")
			})
		}
	}
}

func TestSuccessfulOutCheckPreservesFinalStatus(t *testing.T) {
	for _, kind := range []string{"script", "sql"} {
		for _, route := range []string{"http", "root", "jsonrpc", "internal"} {
			for _, status := range []int{200, 201, 204, 205, 304, 503} {
				t.Run(fmt.Sprintf("%s/%s/%d", kind, route, status), func(t *testing.T) {
					resetJavascriptInclude(t)
					setTestSQLiteDB(t)
					dir := t.TempDir()
					marker := filepath.Join(dir, "push")
					target := APIConfig{OutCheck: writeTestScript(t, fmt.Sprintf(`
if(nyanAllParams.nyan_output.status!==200) throw new Error("wrong body status");
({success:true,status:%d,result:"must not replace body"});`, status)), Push: "events"}
					if kind == "script" {
						target.Script = writeTestScript(t, `({success:true,status:200,result:[{value:7}]});`)
					} else {
						path := filepath.Join(dir, "select.sql")
						writeTestFile(t, path, "SELECT 7 AS value;")
						target.SQL = []string{path}
					}
					setTestSQLFiles(t, map[string]APIConfig{
						"target": target,
						"events": {Script: writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q); ({status:200});`, marker))},
					})
					var body map[string]interface{}
					if route == "internal" {
						result, err := executeAPIWithSnapshot(currentAPISnapshot(), "target", nil)
						if err != nil || result.CheckRejected || result.Status != http.StatusOK {
							t.Fatalf("execution=%+v err=%v", result, err)
						}
						value, err := callNyanAPIFromVMWithSnapshot(currentAPISnapshot(), "target", nil)
						if err != nil {
							t.Fatal(err)
						}
						body = decodeTestJSONObject(t, []byte(value))
					} else {
						path := "/target"
						if route == "root" {
							path = "/?api=target"
						}
						r := httptest.NewRequest(http.MethodGet, path, nil)
						w := httptest.NewRecorder()
						if route == "jsonrpc" {
							r = httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"target","params":{}}`))
							handleJSONRPC(w, r)
						} else {
							handleRequest(w, r)
						}
						if w.Code != http.StatusOK {
							t.Fatalf("HTTP %d, want %d: %s", w.Code, http.StatusOK, w.Body.String())
						}
						body = decodeTestJSONObject(t, w.Body.Bytes())
						if route == "jsonrpc" {
							body = body["result"].(map[string]interface{})
						}
					}
					if body["success"] != true || !reflect.DeepEqual(body["result"], []interface{}{map[string]interface{}{"value": float64(7)}}) || (route != "jsonrpc" && body["status"] != float64(200)) {
						t.Fatalf("original body changed: %#v", body)
					}
					data, err := os.ReadFile(marker)
					if err != nil || string(data) != "ran" {
						t.Fatalf("passed outCheck suppressed Push: %q %v", data, err)
					}
				})
			}
		}
	}
}

func TestAPIResponseStatusLargeNumbers(t *testing.T) {
	if _, err := apiResponseStatus([]byte(`{"status":1e400}`)); err == nil {
		t.Fatal("overflowing status was accepted")
	}
	if status, err := apiResponseStatus([]byte(`{"status":503,"result":1e400}`)); err != nil || status != 503 {
		t.Fatalf("unrelated large number changed status: status=%d err=%v", status, err)
	}
}

func TestAPIResponseStatusAndOutputChecks(t *testing.T) {
	for _, route := range []string{"http", "root", "internal", "jsonrpc"} {
		for _, test := range []struct {
			name, body, out string
			status          int
			invalid, push   bool
		}{
			{name: "created_without_check", body: `{"status":201}`, status: 201, push: true},
			{name: "failure_without_check", body: `{"success":false,"status":503}`, status: 503},
			{name: "missing_status", body: `{"value":7}`, status: 200, push: true},
			{name: "array", body: `[{"status":503}]`, status: 200, push: true},
			{name: "output_rejected", body: `{"status":201}`, out: `({success:false,status:409,result:"denied"});`, status: 409},
			{name: "output_exception", body: `{"status":201}`, out: `throw new Error("output check failed");`, status: 500},
			{name: "informational", body: `{"status":199}`, status: 500, invalid: true},
			{name: "negative", body: `{"status":-1}`, status: 500, invalid: true},
			{name: "out_of_range", body: `{"status":600}`, status: 500, invalid: true},
			{name: "fractional", body: `{"status":201.5}`, status: 500, invalid: true},
			{name: "string", body: `{"status":"503"}`, status: 500, invalid: true},
			{name: "null", body: `{"status":null}`, status: 500, invalid: true},
			{name: "boolean", body: `{"status":true}`, status: 500, invalid: true},
			{name: "huge_number", body: `{"status":1e100}`, status: 500, invalid: true},
		} {
			if route == "jsonrpc" && test.name == "array" {
				continue // JSON-RPC requires an object result independently of status.
			}
			t.Run(route+"/"+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				dir := t.TempDir()
				mark := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q);`, filepath.Join(dir, stage))
				}
				target := APIConfig{Script: writeTestScript(t, fmt.Sprintf(`%q;`, test.body)), Push: "events"}
				if test.out != "" || test.invalid {
					target.OutCheck = writeTestScript(t, mark("out")+`
if (nyanAllParams.nyan_output.status !== 201 || nyanAllParams.nyan_output_status !== 201) throw new Error("wrong output status");
`+test.out)
				}
				setTestSQLFiles(t, map[string]APIConfig{
					"target": target,
					"events": {Script: writeTestScript(t, mark("push")+`({status:200});`)},
				})
				if route == "internal" {
					body, err := callNyanAPIFromVMWithSnapshot(currentAPISnapshot(), "target", nil)
					if test.invalid || test.name == "output_exception" {
						if err == nil {
							t.Fatalf("expected execution error, body=%s", body)
						}
					} else if err != nil {
						t.Fatal(err)
					} else if test.out == "" && body != test.body {
						t.Fatalf("body changed: %s", body)
					} else if test.out != "" && decodeTestJSONObject(t, []byte(body))["status"] != float64(test.status) {
						t.Fatalf("wrong output rejection: %s", body)
					}
				} else {
					path := "/target"
					if route == "root" {
						path = "/?api=target"
					}
					req := httptest.NewRequest(http.MethodGet, path, nil)
					rec := httptest.NewRecorder()
					if route == "jsonrpc" {
						req = httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"target","params":{}}`))
						handleJSONRPC(rec, req)
					} else {
						handleRequest(rec, req)
					}
					if rec.Code != test.status {
						t.Fatalf("status=%d, want %d: %s", rec.Code, test.status, rec.Body.String())
					}
					if route != "jsonrpc" && !test.invalid && test.out == "" && rec.Body.String() != test.body {
						t.Fatalf("body changed: %s", rec.Body.String())
					}
					if test.invalid && !strings.Contains(rec.Body.String(), "API response status") {
						t.Fatalf("missing status validation error: %s", rec.Body.String())
					}
				}
				for stage, want := range map[string]bool{"out": test.out != "", "push": test.push} {
					data, err := os.ReadFile(filepath.Join(dir, stage))
					if want {
						if err != nil || string(data) != "ran" {
							t.Fatalf("%s did not run: %q %v", stage, data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Fatalf("unexpected %s execution: %q %v", stage, data, err)
					}
				}
			})
		}
	}
}

func TestInternalPushWaitsForParentCommit(t *testing.T) {
	for _, test := range []struct {
		name, child, parent string
		want                string
	}{
		{"both_success", `({success:true,status:200});`, `({success:true,status:200});`, "after,child,parent,"},
		{"child_failed", `({success:false,status:200});`, `({success:true,status:200});`, "after,parent,"},
		{"child_unavailable", `({success:true,status:503});`, `({success:true,status:200});`, "after,parent,"},
		{"parent_failed", `({success:true,status:200});`, `({success:false,status:200});`, "after,child,"},
		{"parent_exception", `({success:true,status:200});`, `throw new Error("parent failed");`, "after,"},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t)
			trace := filepath.Join(t.TempDir(), "trace")
			mark := func(stage string) string {
				return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode((nyanGetFile(%q)||"")+%q),%q);`, trace, stage+",", trace)
			}
			setTestSQLFiles(t, map[string]APIConfig{
				"parent":       {Script: writeTestScript(t, `nyanCallMe({api:"child"});`+mark("after")+test.parent), Push: "parent_event"},
				"child":        {Script: writeTestScript(t, test.child), Push: "child_event"},
				"child_event":  {Script: writeTestScript(t, mark("child")+`({ok:true});`)},
				"parent_event": {Script: writeTestScript(t, mark("parent")+`({ok:true});`)},
			})
			rec := httptest.NewRecorder()
			handleRequest(rec, httptest.NewRequest(http.MethodGet, "/parent", nil))
			data, err := os.ReadFile(trace)
			if err != nil || string(data) != test.want {
				t.Fatalf("trace=%q want=%q err=%v", data, test.want, err)
			}
			if (rec.Code == http.StatusInternalServerError) != (test.name == "parent_exception") {
				t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPushChecksPreserveOriginResponse(t *testing.T) {
	const originBody = `{"success":true,"status":200,"result":{"message":"origin"}}`
	const pushedBody = `{"success":true,"status":200,"result":[{"value":7}]}`
	const allow = `({success:true,status:200});`
	for _, test := range []struct {
		name        string
		paramCheck  string
		outCheck    string
		sql         bool
		bodyError   bool
		cycleParams bool
		wantBody    bool
		wantOut     bool
		wantPush    bool
	}{
		{name: "javascript_success", paramCheck: allow, outCheck: allow, wantBody: true, wantOut: true, wantPush: true},
		{name: "sql_success", paramCheck: allow, outCheck: allow, sql: true, wantOut: true, wantPush: true},
		{name: "param_rejected", paramCheck: `({success:false,status:403,error:"denied"});`, outCheck: allow},
		{name: "param_exception", paramCheck: `throw new Error("input check failed");`, outCheck: allow},
		{name: "param_result_getter_exception", paramCheck: `({get success(){throw new Error("input result failed");},status:200});`, outCheck: allow},
		{name: "javascript_exception", paramCheck: allow, outCheck: allow, bodyError: true, wantBody: true},
		{name: "sql_exception", paramCheck: allow, outCheck: allow, sql: true, bodyError: true},
		{name: "out_rejected", paramCheck: allow, outCheck: `({success:false,status:409,error:"denied"});`, wantBody: true, wantOut: true},
		{name: "out_exception", paramCheck: allow, outCheck: `throw new Error("output check failed");`, wantBody: true, wantOut: true},
		{name: "out_result_getter_exception", paramCheck: allow, outCheck: `({get success(){throw new Error("output result failed");},status:200});`, wantBody: true, wantOut: true},
		{name: "out_success_202", paramCheck: allow, outCheck: `({success:true,status:202});`, wantBody: true, wantOut: true, wantPush: true},
		{name: "out_success_503", paramCheck: allow, outCheck: `({success:true,status:503});`, wantBody: true, wantOut: true, wantPush: true},
		{name: "cyclic_origin_parameters", paramCheck: allow, outCheck: allow, cycleParams: true},
	} {
		for _, route := range []string{"http", "nyanCallMe"} {
			t.Run(test.name+"/"+route, func(t *testing.T) {
				resetJavascriptInclude(t)
				testDB := setTestSQLiteDB(t)
				if _, err := testDB.Exec(`CREATE TABLE origin_changes (value INTEGER);`); err != nil {
					t.Fatal(err)
				}
				dir := t.TempDir()
				marker := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("executed"), %q);`, filepath.Join(dir, stage))
				}
				paramCheck := writeTestScript(t, marker("param")+`
if (nyanAllParams.api !== "events" || nyanAllParams.value !== "7") {
  throw new Error("Push changed the original parameters");
}
`+test.paramCheck)
				outCheck := writeTestScript(t, marker("out")+fmt.Sprintf(`
if (nyanAllParams.api !== "events" || nyanAllParams.value !== "7" ||
    nyanAllParams.nyan_output_status !== 200 ||
    nyanAllParams.nyan_output_content_type !== "application/json" ||
    nyanAllParams.nyan_output_body !== %q ||
    nyanAllParams.nyan_output.body !== %q) {
  throw new Error("outCheck received unexpected Push output or parameters");
}
`, pushedBody, pushedBody)+test.outCheck)
				target := APIConfig{ParamCheck: paramCheck, OutCheck: outCheck, Push: "nested"}
				if test.sql {
					target.SQL = []string{filepath.Join(dir, "list.sql")}
					query := `SELECT CAST(/*value*/0 AS INTEGER) AS value;`
					if test.bodyError {
						query = `SELECT * FROM missing_push_table;`
					}
					writeTestFile(t, target.SQL[0], query)
				} else {
					body := fmt.Sprintf(`%q;`, pushedBody)
					if test.bodyError {
						body = `throw new Error("Push body failed");`
					}
					target.Script = writeTestScript(t, marker("body")+body)
				}
				insertSQL := filepath.Join(dir, "origin_insert.sql")
				writeTestFile(t, insertSQL, `INSERT INTO origin_changes (value) VALUES (1);`)
				originScript := fmt.Sprintf(`nyanRunSQL(%q);`, insertSQL)
				if test.cycleParams {
					originScript += `nyanAllParams.loop = nyanAllParams;`
				}
				originScript += fmt.Sprintf(`%q;`, originBody)
				setTestSQLFiles(t, map[string]APIConfig{
					"origin": {Script: writeTestScript(t, originScript), Push: "events"},
					"events": target,
					"nested": {Script: writeTestScript(t, marker("nested")+`"nested";`)},
				})
				snapshot := currentAPISnapshot()
				conn, testHub := newPushCheckSubscriber(t, "events")
				switch route {
				case "http":
					request := httptest.NewRequest(http.MethodPost, "/origin?value=7", nil)
					request.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					recorder := httptest.NewRecorder()
					unifiedHandler(recorder, request)
					if recorder.Code != http.StatusOK || recorder.Body.String() != originBody {
						t.Fatalf("Push changed origin response: HTTP %d, body=%s", recorder.Code, recorder.Body.String())
					}
				case "nyanCallMe":
					vm := goja.New()
					registerNyanFuncs(vm, snapshot, map[string]interface{}{}, nil)
					value, err := vm.RunString(`JSON.stringify(nyanCallMe({api:"origin",value:"7"}));`)
					if err != nil {
						t.Fatalf("Push error reached nyanCallMe caller: %v", err)
					}
					if !reflect.DeepEqual(decodeTestJSONObject(t, []byte(value.String())), decodeTestJSONObject(t, []byte(originBody))) {
						t.Fatalf("Push changed nyanCallMe result: %s", value.String())
					}
				}
				var committedChanges int
				if err := testDB.QueryRow(`SELECT COUNT(*) FROM origin_changes;`).Scan(&committedChanges); err != nil {
					t.Fatal(err)
				}
				if committedChanges != 1 {
					t.Fatalf("Push changed origin database update: got %d rows, want 1", committedChanges)
				}
				for stage, want := range map[string]bool{"param": !test.cycleParams, "body": test.wantBody, "out": test.wantOut, "nested": false} {
					_, err := os.Stat(filepath.Join(dir, stage))
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if got := err == nil; got != want {
						t.Errorf("%s executed=%v, want %v", stage, got, want)
					}
				}
				// Push is synchronous. A marker sent afterward must be the next
				// frame when the Push was rejected; no timeout is needed to prove absence.
				const sentinel = "push-check-complete"
				testHub.Broadcast("events", []byte(sentinel))
				if test.wantPush {
					assertPushCheckFrame(t, conn, pushedBody)
				}
				assertPushCheckFrame(t, conn, sentinel)
			})
		}
	}
}

func TestPushSQLMatchesDirectAPIExecution(t *testing.T) {
	const expected = `{"success":true,"status":200,"result":[{"id":3,"value":16}]}`
	for _, test := range []struct {
		name       string
		failSQL    int
		rejectIn   bool
		rejectOut  bool
		wantRows   int
		wantOutput bool
		wantPush   bool
	}{
		{name: "all_files_in_order", wantRows: 1, wantOutput: true, wantPush: true},
		{name: "second_file_fails", failSQL: 2},
		{name: "last_file_fails", failSQL: 3},
		{name: "input_rejected", rejectIn: true},
		{name: "output_rejected", rejectOut: true, wantRows: 1, wantOutput: true},
	} {
		for _, route := range []string{"http", "nyanCallMe", "push"} {
			t.Run(test.name+"/"+route, func(t *testing.T) {
				resetJavascriptInclude(t)
				testDB := setTestSQLiteDB(t)
				for _, query := range []string{`CREATE TABLE items (id INTEGER, value INTEGER);`, `CREATE TABLE origin_changes (value INTEGER);`} {
					if _, err := testDB.Exec(query); err != nil {
						t.Fatal(err)
					}
				}
				dir := t.TempDir()
				marker := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode((nyanGetFile(%q) || "") + "x"), %q);`, filepath.Join(dir, stage), filepath.Join(dir, stage))
				}
				paramResult := `({success:true,status:200});`
				if test.rejectIn {
					paramResult = `({success:false,status:403,error:"input rejected"});`
				}
				paramCheck := writeTestScript(t, marker("param")+`
if (nyanAllParams.api !== "events" || Number(nyanAllParams.value) !== 7) throw new Error("wrong parameters");
nyanAllParams.value = Number(nyanAllParams.value) + 1;
`+paramResult)
				outResult := `({success:true,status:200});`
				if test.rejectOut {
					outResult = `({success:false,status:409,error:"output rejected"});`
				}
				outCheck := writeTestScript(t, fmt.Sprintf(`
if (nyanAllParams.api !== "events" || nyanAllParams.value !== 8 || nyanAllParams.nyan_output.body !== %q) {
  throw new Error("SQL order, parameters, or final output differs");
}
`, expected)+marker("out")+outResult)
				queries := []string{
					`INSERT INTO items (id, value) VALUES (/*id*/0, /*value*/0) RETURNING id, value;`,
					`UPDATE items SET value = value * 2 WHERE id = /*id*/0;`,
					`SELECT id, value FROM items
/*BEGIN*/
WHERE
/*IF id != null*/
  id = /*id*/0
/*END*/
/*IF omitted != null*/
  AND value = /*omitted*/0
/*END*/
/*END*/;`,
				}
				paths := make([]string, len(queries))
				for index, query := range queries {
					if test.failSQL == index+1 {
						query = `SELECT * FROM missing_table;`
					}
					paths[index] = filepath.Join(dir, fmt.Sprintf("%d.sql", index+1))
					writeTestFile(t, paths[index], query)
				}
				originSQL := filepath.Join(dir, "origin.sql")
				writeTestFile(t, originSQL, `INSERT INTO origin_changes (value) VALUES (1);`)
				const originBody = `{"origin":"ok"}`
				setTestSQLFiles(t, map[string]APIConfig{
					"origin": {Script: writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); %q;`, originSQL, originBody)), Push: "events"},
					"events": {SQL: paths, ParamCheck: paramCheck, OutCheck: outCheck},
				})
				var body string
				var callErr error
				if route == "push" {
					conn, testHub := newPushCheckSubscriber(t, "events")
					req := httptest.NewRequest(http.MethodPost, "/origin?id=3&value=7", nil)
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					rec := httptest.NewRecorder()
					unifiedHandler(rec, req)
					if rec.Code != http.StatusOK || rec.Body.String() != originBody {
						t.Fatalf("Push affected origin: status=%d body=%s", rec.Code, rec.Body.String())
					}
					var originCount int
					if err := testDB.QueryRow(`SELECT COUNT(*) FROM origin_changes`).Scan(&originCount); err != nil || originCount != 1 {
						t.Fatalf("origin update count=%d err=%v", originCount, err)
					}
					const sentinel = "sql-push-complete"
					testHub.Broadcast("events", []byte(sentinel))
					if test.wantPush {
						assertPushCheckFrame(t, conn, expected)
					}
					assertPushCheckFrame(t, conn, sentinel)
				} else if route == "http" {
					req := httptest.NewRequest(http.MethodPost, "/events?id=3&value=7", nil)
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					rec := httptest.NewRecorder()
					unifiedHandler(rec, req)
					body = rec.Body.String()
				} else {
					body, callErr = callNyanAPIFromVMWithSnapshot(currentAPISnapshot(), "events", map[string]interface{}{"id": 3, "value": 7})
				}
				if route != "push" {
					if test.wantPush && (callErr != nil || body != expected) {
						t.Fatalf("direct API result=%s err=%v", body, callErr)
					}
					if !test.wantPush && callErr == nil && decodeTestJSONObject(t, []byte(body))["success"] != false {
						t.Fatalf("direct API failure was not reported: %s", body)
					}
				}
				var rows int
				if err := testDB.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&rows); err != nil || rows != test.wantRows {
					t.Fatalf("committed SQL rows=%d, want %d; err=%v", rows, test.wantRows, err)
				}
				for stage, want := range map[string]bool{"param": true, "out": test.wantOutput} {
					data, err := os.ReadFile(filepath.Join(dir, stage))
					if want {
						if err != nil || string(data) != "x" {
							t.Errorf("%s must run exactly once: marker=%q err=%v", stage, data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Errorf("%s should not run: marker=%q err=%v", stage, data, err)
					}
				}
			})
		}
	}
}

func TestAPIWithoutBody(t *testing.T) {
	for _, route := range []string{"http", "root", "callme"} {
		for _, test := range []struct {
			name, check string
			checkOnly   bool
			status      int
		}{
			{name: "no_check", status: 400},
			{name: "allowed", check: `({success:true,status:200,result:{checked:true}});`, status: 400},
			{name: "denied", check: `({success:false,status:403,result:{checked:true}});`, status: 403},
			{name: "check_only", check: `({success:true,status:200,result:{checked:true}});`, checkOnly: true, status: 200},
			{name: "check_only_missing", checkOnly: true, status: 404},
		} {
			t.Run(route+"/"+test.name, func(t *testing.T) {
				resetJavascriptInclude(t)
				dir := t.TempDir()
				marker := func(stage string) string {
					return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"), %q);`, filepath.Join(dir, stage))
				}
				target := APIConfig{
					OutCheck: writeTestScript(t, marker("out")+`({success:true,status:200});`),
					Push:     "events",
				}
				if test.check != "" {
					target.ParamCheck = writeTestScript(t, marker("param")+test.check)
				}
				setTestSQLFiles(t, map[string]APIConfig{
					"target": target,
					"events": {Script: writeTestScript(t, marker("push")+`({success:true,status:200});`)},
				})
				var body map[string]interface{}
				if route == "callme" {
					vm := goja.New()
					registerNyanFuncs(vm, currentAPISnapshot(), nil, nil)
					argument := `{"api":"target"}`
					if test.checkOnly {
						argument = `{"api":"target","nyan_mode":"checkOnly"}`
					}
					value, err := vm.RunString("JSON.stringify(nyanCallMe(" + argument + "))")
					if test.status == 400 || test.status == 404 {
						want := "No script or SQL defined"
						if test.status == 404 {
							want = "No check script"
						}
						if err == nil || !strings.Contains(err.Error(), want) {
							t.Fatalf("expected JavaScript exception %q, value=%v err=%v", want, value, err)
						}
					} else {
						if err != nil {
							t.Fatal(err)
						}
						body = decodeTestJSONObject(t, []byte(value.String()))
					}
				} else {
					url := "/target?value=1"
					if route == "root" {
						url = "/?api=target"
					}
					if test.checkOnly {
						url += "&nyan_mode=checkOnly"
					}
					req := httptest.NewRequest(http.MethodGet, url, nil)
					req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
					rec := httptest.NewRecorder()
					unifiedHandler(rec, req)
					if rec.Code != test.status {
						t.Fatalf("status=%d, want %d: %s", rec.Code, test.status, rec.Body.String())
					}
					body = decodeTestJSONObject(t, rec.Body.Bytes())
				}
				if body != nil {
					if body["status"] != float64(test.status) || body["success"] != (test.status == 200) {
						t.Fatalf("unexpected response: %#v", body)
					}
					if test.status == 200 || test.status == 403 {
						if !reflect.DeepEqual(body["result"], map[string]interface{}{"checked": true}) {
							t.Fatalf("check result lost: %#v", body)
						}
					} else if body["result"] != nil || body["error"] == nil {
						t.Fatalf("expected error without check result: %#v", body)
					}
				}
				for _, stage := range []string{"param", "out", "push"} {
					data, err := os.ReadFile(filepath.Join(dir, stage))
					if stage == "param" && test.check != "" {
						if err != nil || string(data) != "ran" {
							t.Fatalf("paramCheck did not run: data=%q err=%v", data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Fatalf("unexpected %s execution: data=%q err=%v", stage, data, err)
					}
				}
			})
		}
	}
}

func TestPushRejectsAPIWithoutBody(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	const body = `{"success":true,"status":200,"result":{"value":7}}`
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprint(reject), func(t *testing.T) {
			marker := filepath.Join(dir, fmt.Sprint(reject))
			setTestSQLFiles(t, map[string]APIConfig{
				"events": {
					ParamCheck: writeTestScript(t, fmt.Sprintf(`%q;`, body)),
					OutCheck: writeTestScript(t, fmt.Sprintf(`
if (nyanAllParams.nyan_output.body !== %q) throw new Error("wrong output");
nyanSaveFile(nyanBase64Encode("checked"), %q);
({success:%t,status:%d});`, body, marker, !reject, map[bool]int{false: 200, true: 409}[reject])),
				},
			})
			conn, testHub := newPushCheckSubscriber(t, "events")
			performPush(currentAPISnapshot(), APIConfig{Push: "events"}, map[string]interface{}{})
			data, err := os.ReadFile(marker)
			if !os.IsNotExist(err) {
				t.Fatalf("outCheck ran without an API body: marker=%q err=%v", data, err)
			}
			const sentinel = "param-only-push-complete"
			testHub.Broadcast("events", []byte(sentinel))
			assertPushCheckFrame(t, conn, sentinel)
		})
	}
}

func TestPushChecksDoNotMutateOriginParameters(t *testing.T) {
	for _, stage := range []string{"paramCheck", "outCheck"} {
		t.Run(stage, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t)
			params := map[string]interface{}{
				"api": "origin",
				"nested": map[string]interface{}{
					"value": "original",
					"items": []interface{}{map[string]interface{}{"value": "original"}},
				},
			}
			want := map[string]interface{}{
				"api": "origin",
				"nested": map[string]interface{}{
					"value": "original",
					"items": []interface{}{map[string]interface{}{"value": "original"}},
				},
			}
			marker := filepath.Join(t.TempDir(), "executed")
			check := writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("executed"), %q);`, marker)+`
nyanAllParams.api = "changed";
nyanAllParams.nested.value = "changed";
nyanAllParams.nested.items[0].value = "changed";
({success:false,status:403});
`)
			target := APIConfig{Script: writeTestScript(t, `"result";`)}
			if stage == "paramCheck" {
				target.ParamCheck = check
			} else {
				target.OutCheck = check
			}
			setTestSQLFiles(t, map[string]APIConfig{"events": target})
			performPush(currentAPISnapshot(), APIConfig{Push: "events"}, params)
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("Push %s was not executed: %v", stage, err)
			}
			if !reflect.DeepEqual(params, want) {
				t.Fatalf("Push %s mutated origin parameters: got %#v, want %#v", stage, params, want)
			}
		})
	}
}

func newPushCheckSubscriber(t *testing.T, channel string) (*websocket.Conn, *Hub) {
	t.Helper()
	oldHub := hub
	testHub := NewHub()
	hub = testHub
	t.Cleanup(func() { hub = oldHub })
	finished := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- struct{}{} }()
		// This fixture tests Push execution checks, independently of connection checks.
		handleWebSocketWithSnapshot(&APIConfigSnapshot{}, w, r)
	}))
	t.Cleanup(server.Close)
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/"+channel, http.Header{"Origin": []string{server.URL}})
	if err != nil {
		if response != nil {
			_ = response.Body.Close()
		}
		t.Fatalf("WebSocket handshake failed: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		waitForSignal(t, finished, "Push test WebSocket handler exit")
	})
	waitForCondition(t, "Push test WebSocket registration", func() bool {
		testHub.mu.Lock()
		defer testHub.mu.Unlock()
		return len(testHub.clients[channel]) == 1
	})
	return conn, testHub
}

func assertPushCheckFrame(t *testing.T, conn *websocket.Conn, want string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	messageType, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("Push frame read failed: %v", err)
	}
	if messageType != websocket.TextMessage || string(message) != want {
		t.Fatalf("Push frame: type=%d body=%s, want %s", messageType, message, want)
	}
}

func TestNyanCallMeUsesAPINameWithoutFilePathResolution(t *testing.T) {
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	testDB.SetMaxOpenConns(2)
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "api.json")
	targetScript := filepath.Join(dir, "child", "target.js")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child/api.json"}}`)
	writeTestFile(t, filepath.Join(dir, "child", "api.json"), `{"target":{"script":"target.js"},"caller":{"script":"caller.js"}}`)
	writeTestFile(t, targetScript, `({called:nyanAllParams.api});`)
	writeTestFile(t, filepath.Join(dir, "child", "caller.js"), `nyanCallMe({api:nyanAllParams.target});`)
	snapshot := loadTestAPIConfig(t, rootPath).Snapshot
	for _, name := range []string{
		"sub/target", "target", "./sub/target", "sub/../sub/target", targetScript,
	} {
		t.Run(name, func(t *testing.T) {
			result, err := callNyanAPIFromVMWithSnapshot(snapshot, "sub/caller", map[string]interface{}{"target": name})
			if name != "sub/target" {
				if err == nil || !strings.Contains(err.Error(), "API config not found") {
					t.Fatalf("nonexistent API name %q: result=%q error=%v", name, result, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := decodeTestJSONObject(t, []byte(result)); got["called"] != name {
				t.Fatalf("called API=%v, want %q", got["called"], name)
			}
		})
	}
}

func TestRuntimeFilePathsUseRootAPIThroughIncludes(t *testing.T) {
	resetJavascriptInclude(t)
	testDB := setTestSQLiteDB(t)
	// The caller and its nested API each hold a script transaction.
	testDB.SetMaxOpenConns(2)
	rootDir, workingDir := t.TempDir(), t.TempDir()
	childDir := filepath.Join(rootDir, "nested", "deep")
	rootPath := filepath.Join(rootDir, "api.json")
	writeTestFile(t, rootPath, `{
  "nested":{"type":"include","path":"nested/api.json"},
  "root":{"script":"nested/deep/main.js","paramCheck":"nested/deep/param.js","outCheck":"nested/deep/out.js"},
  "caller":{"script":"caller.js"}
}`)
	writeTestFile(t, filepath.Join(rootDir, "nested", "api.json"), `{"deep":{"type":"include","path":"deep/api.json"}}`)
	writeTestFile(t, filepath.Join(childDir, "api.json"), `{"run":{"script":"main.js","paramCheck":"param.js","outCheck":"out.js"}}`)
	writeTestFile(t, filepath.Join(rootDir, "data", "input.txt"), "root")
	writeTestFile(t, filepath.Join(rootDir, "sql", "value.sql"), `SELECT 7 AS value;`)
	for _, otherDir := range []string{childDir, workingDir} {
		writeTestFile(t, filepath.Join(otherDir, "data", "input.txt"), "wrong base")
		writeTestFile(t, filepath.Join(otherDir, "sql", "value.sql"), `SELECT 99 AS value;`)
	}
	phaseScript := func(phase, result string) string {
		return fmt.Sprintf(`
if (nyanGetFile("./data/input.txt") !== "root") throw new Error("wrong read base");
if (nyanRunSQL("./sql/value.sql", {})[0].value !== 7) throw new Error("wrong SQL base");
const destination = "./output/" + nyanAllParams.prefix + "-%s.txt";
nyanSaveFile(nyanBase64Encode("%s"), destination);
if (nyanGetFile(destination) !== "%s") throw new Error("saved file was not readable");
if (nyanWriteTextFile(destination + ".text", "猫") !== true) throw new Error("text write failed");
if (nyanWriteBase64File(destination + ".bin", "AAH/") !== true) throw new Error("binary write failed");
if (nyanGetFile(destination + ".text") !== "猫") throw new Error("wrong text base");
%s;
`, phase, phase, phase, result)
	}
	writeTestFile(t, filepath.Join(childDir, "param.js"), phaseScript("param", `({success:true,status:200})`))
	writeTestFile(t, filepath.Join(childDir, "main.js"), phaseScript("body", `({value:7})`))
	writeTestFile(t, filepath.Join(childDir, "out.js"), phaseScript("out", `({success:true,status:200})`))
	writeTestFile(t, filepath.Join(rootDir, "caller.js"), `
nyanSaveFile(nyanBase64Encode("caller"), "./output/caller.txt");
nyanCallMe({api:"nested/deep/run",prefix:nyanAllParams.prefix});
`)
	snapshot := loadTestAPIConfig(t, rootPath).Snapshot
	// An already captured execution must retain its root after another snapshot is published.
	otherRoot := filepath.Join(t.TempDir(), "api.json")
	writeTestFile(t, otherRoot, `{}`)
	setTestAPISnapshot(t, loadTestAPIConfig(t, otherRoot).Snapshot)
	t.Chdir(workingDir)
	for _, test := range []struct{ api, prefix string }{
		{"root", "root"}, {"nested/deep/run", "included"}, {"caller", "internal"},
	} {
		t.Run(test.prefix, func(t *testing.T) {
			result, err := callNyanAPIFromVMWithSnapshot(snapshot, test.api, map[string]interface{}{"prefix": test.prefix})
			if err != nil {
				t.Fatal(err)
			}
			if got := decodeTestJSONObject(t, []byte(result)); got["value"] != float64(7) {
				t.Fatalf("API result=%s", result)
			}
			for _, phase := range []string{"param", "body", "out"} {
				content, err := os.ReadFile(filepath.Join(rootDir, "output", test.prefix+"-"+phase+".txt"))
				if err != nil || string(content) != phase {
					t.Fatalf("%s output=%q, err=%v", phase, content, err)
				}
				for suffix, want := range map[string]string{".text": "猫", ".bin": "\x00\x01\xff"} {
					data, err := os.ReadFile(filepath.Join(rootDir, "output", test.prefix+"-"+phase+".txt"+suffix))
					if err != nil || string(data) != want {
						t.Fatalf("new writer %s/%s = %q, err=%v", phase, suffix, data, err)
					}
				}
			}
		})
	}
	for _, wrongDir := range []string{childDir, workingDir, filepath.Dir(otherRoot)} {
		if _, err := os.Stat(filepath.Join(wrongDir, "output")); !os.IsNotExist(err) {
			t.Fatalf("output was created outside the captured root: %s (err=%v)", wrongDir, err)
		}
	}
	if content, err := os.ReadFile(filepath.Join(rootDir, "output", "caller.txt")); err != nil || string(content) != "caller" {
		t.Fatalf("caller output=%q, err=%v", content, err)
	}
}

func TestRuntimeFilePathsKeepAbsolutePaths(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	rootPath := filepath.Join(t.TempDir(), "api.json")
	writeTestFile(t, rootPath, `{}`)
	snapshot := loadTestAPIConfig(t, rootPath).Snapshot
	externalDir := t.TempDir()
	destination := filepath.Join(externalDir, "saved", "hello.txt")
	sqlFile := filepath.Join(externalDir, "value.sql")
	writeTestFile(t, sqlFile, `SELECT 'absolute' AS value;`)
	script := writeTestScript(t, fmt.Sprintf(`
nyanSaveFile(nyanBase64Encode("hello"), %q);
({text:nyanGetFile(%q), value:nyanRunSQL(%q, {})[0].value,
  missing:nyanGetFile("./missing.txt"), directory:nyanGetFile(%q)});
`, destination, destination, sqlFile, externalDir))
	result, err := runScriptWithSnapshot(snapshot, []string{script}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeTestJSONObject(t, []byte(result))
	if got["text"] != "hello" || got["value"] != "absolute" || got["missing"] != nil || got["directory"] != nil {
		t.Fatalf("absolute path results=%s", result)
	}
	if content, err := os.ReadFile(destination); err != nil || string(content) != "hello" {
		t.Fatalf("saved absolute path content=%q err=%v", content, err)
	}
}

func TestRuntimeFilePathsPreserveSQLAllowlist(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "api.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child/api.json"}}`)
	writeTestFile(t, filepath.Join(dir, "child", "api.json"), `{
  "run":{"script":"run.js","runtime":{"capabilities":["sql"],"sqlFiles":["../sql/allowed.sql"]}}
}`)
	writeTestFile(t, filepath.Join(dir, "sql", "allowed.sql"), `SELECT 'allowed' AS value;`)
	writeTestFile(t, filepath.Join(dir, "sql", "denied.sql"), `SELECT 'denied' AS value;`)
	writeTestFile(t, filepath.Join(dir, "child", "run.js"), `
({value:nyanRunSQL(nyanAllParams.path, {})[0].value, readType:typeof nyanGetFile, saveType:typeof nyanSaveFile});
`)
	snapshot := loadTestAPIConfig(t, rootPath).Snapshot
	definition := snapshot.Definitions["sub/run"]
	result, err := runScriptWithRuntimeWithSnapshot(snapshot, []string{definition.Script}, map[string]interface{}{"path": "./sql/allowed.sql"}, definition.Runtime, true)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeTestJSONObject(t, []byte(result))
	if got["value"] != "allowed" || got["readType"] != "undefined" || got["saveType"] != "undefined" {
		t.Fatalf("restricted result=%s", result)
	}
	if _, err := runScriptWithRuntimeWithSnapshot(snapshot, []string{definition.Script}, map[string]interface{}{"path": "./sql/denied.sql"}, definition.Runtime, true); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("unlisted SQL error=%v", err)
	}
}

func TestRuntimeFilePathsUseRootSymlinkLocation(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	linkDir, targetDir := t.TempDir(), t.TempDir()
	targetPath := filepath.Join(targetDir, "api.json")
	rootPath := filepath.Join(linkDir, "api.json")
	writeTestFile(t, targetPath, `{}`)
	if err := os.Symlink(targetPath, rootPath); err != nil {
		t.Fatal(err)
	}
	snapshot := loadTestAPIConfig(t, rootPath).Snapshot
	script := writeTestScript(t, `nyanSaveFile("aGVsbG8=", "./hello.txt"); nyanGetFile("./hello.txt");`)
	result, err := runScriptWithSnapshot(snapshot, []string{script}, nil)
	if err != nil || result != "hello" {
		t.Fatalf("result=%q err=%v", result, err)
	}
	if content, err := os.ReadFile(filepath.Join(linkDir, "hello.txt")); err != nil || string(content) != "hello" {
		t.Fatalf("root symlink folder content=%q err=%v", content, err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("file was saved under symlink target folder: %v", err)
	}
}

type symlinkReloadFixture struct {
	rootPath, linkPath, firstPath, secondPath, apiName string
}

func newSymlinkReloadFixture(t *testing.T, included bool) symlinkReloadFixture {
	t.Helper()
	dir := t.TempDir()
	fixture := symlinkReloadFixture{
		rootPath: filepath.Join(dir, "api.json"), linkPath: filepath.Join(dir, "current.json"),
		firstPath: filepath.Join(dir, "v1.json"), secondPath: filepath.Join(dir, "v2.json"),
		apiName: "item",
	}
	writeTestFile(t, fixture.firstPath, `{"item":{"description":"initial"}}`)
	writeTestFile(t, fixture.secondPath, `{"item":{"description":"initial"}}`)
	replaceTestSymlink(t, fixture.linkPath, "v1.json")
	if included {
		writeTestFile(t, fixture.rootPath, `{"sub":{"type":"include","path":"current.json"}}`)
		fixture.apiName = "sub/item"
	} else {
		fixture.rootPath = fixture.linkPath
	}
	return fixture
}

func replaceTestSymlink(t *testing.T, linkPath, target string) {
	t.Helper()
	temporary := linkPath + ".next"
	if err := os.Symlink(target, temporary); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	if err := os.Rename(temporary, linkPath); err != nil {
		t.Fatalf("replace symlink: %v", err)
	}
}

func TestReloadAPIConfigGraphRetargetsRootAndIncludeSymlinks(t *testing.T) {
	for _, included := range []bool{false, true} {
		name := "root"
		if included {
			name = "include"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newSymlinkReloadFixture(t, included)
			initial := loadTestAPIConfig(t, fixture.rootPath)
			setTestAPISnapshot(t, initial.Snapshot)
			// The bytes are identical, but subsequent edits must follow the new target.
			replaceTestSymlink(t, fixture.linkPath, "v2.json")
			if err := verifyAPIFileStates(initial.Snapshot.Files); err == nil {
				t.Fatal("retargeted symlink was accepted as the original file state")
			}
			observed, reloaded, err := reloadAPIConfigGraphIfChanged(fixture.rootPath, initial.Snapshot.Files)
			if err != nil || !reloaded {
				t.Fatalf("retarget with identical content: reloaded=%t err=%v", reloaded, err)
			}
			writeTestFile(t, fixture.firstPath, `{"item":{"description":"old target changed"}}`)
			observed, reloaded, err = reloadAPIConfigGraphIfChanged(fixture.rootPath, observed)
			if err != nil || reloaded {
				t.Fatalf("unreferenced old target triggered reload: reloaded=%t err=%v", reloaded, err)
			}
			writeTestFile(t, fixture.secondPath, `{"item":{"description":"new target changed"}}`)
			_, reloaded, err = reloadAPIConfigGraphIfChanged(fixture.rootPath, observed)
			if err != nil || !reloaded {
				t.Fatalf("new target edit: reloaded=%t err=%v", reloaded, err)
			}
			if got := currentSQLFiles()[fixture.apiName].Description; got != "new target changed" {
				t.Fatalf("description=%q, want new target changed", got)
			}
		})
	}
}

func TestReloadAPIConfigGraphWatchesEachSymlinkToSharedTarget(t *testing.T) {
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "api.json")
	firstLink := filepath.Join(dir, "first.json")
	secondLink := filepath.Join(dir, "second.json")
	writeTestFile(t, rootPath, `{"first":{"type":"include","path":"first.json"},"second":{"type":"include","path":"second.json"}}`)
	writeTestFile(t, filepath.Join(dir, "shared.json"), `{"item":{"description":"shared"}}`)
	writeTestFile(t, filepath.Join(dir, "new.json"), `{"item":{"description":"new"}}`)
	replaceTestSymlink(t, firstLink, "shared.json")
	replaceTestSymlink(t, secondLink, "shared.json")
	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)

	replaceTestSymlink(t, firstLink, "new.json")
	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("retarget first alias: reloaded=%t err=%v", reloaded, err)
	}
	if currentSQLFiles()["first/item"].Description != "new" || currentSQLFiles()["second/item"].Description != "shared" {
		t.Fatal("retargeting one alias did not preserve the other mount")
	}
	writeTestFile(t, filepath.Join(dir, "shared.json"), `{"item":{"description":"shared updated"}}`)
	_, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("edit remaining shared target: reloaded=%t err=%v", reloaded, err)
	}
	if currentSQLFiles()["first/item"].Description != "new" || currentSQLFiles()["second/item"].Description != "shared updated" {
		t.Fatal("remaining alias no longer follows its target")
	}
}

func TestReloadAPIConfigGraphSymlinkFailureRetainsSnapshotAndRecovers(t *testing.T) {
	for _, included := range []bool{false, true} {
		name := "root"
		if included {
			name = "include"
		}
		for _, failure := range []string{"missing", "invalid", "cycle"} {
			t.Run(name+"/"+failure, func(t *testing.T) {
				fixture := newSymlinkReloadFixture(t, included)
				initial := loadTestAPIConfig(t, fixture.rootPath)
				setTestAPISnapshot(t, initial.Snapshot)
				badPath := filepath.Join(filepath.Dir(fixture.linkPath), "bad.json")
				wantError := "file not found"
				switch failure {
				case "invalid":
					writeTestFile(t, badPath, `{"broken":`)
					wantError = ""
				case "cycle":
					writeTestFile(t, badPath, `{"again":{"type":"include","path":"current.json"}}`)
					wantError = "cycle"
				}
				replaceTestSymlink(t, fixture.linkPath, "bad.json")
				observed, reloaded, err := reloadAPIConfigGraphIfChanged(fixture.rootPath, initial.Snapshot.Files)
				if err == nil || !strings.Contains(err.Error(), wantError) || reloaded {
					t.Fatalf("invalid target: reloaded=%t err=%v, want error containing %q", reloaded, err, wantError)
				}
				if currentAPISnapshot() != initial.Snapshot {
					t.Fatal("failed reload replaced the active snapshot")
				}
				observed, reloaded, err = reloadAPIConfigGraphIfChanged(fixture.rootPath, observed)
				if err != nil || reloaded {
					t.Fatalf("unchanged failed target was retried: reloaded=%t err=%v", reloaded, err)
				}
				if failure == "missing" {
					// A dangling link must also recover when its target is created.
					writeTestFile(t, badPath, `{"item":{"description":"recovered"}}`)
				} else {
					// Keep the bad target unchanged and recover by switching the link.
					writeTestFile(t, fixture.secondPath, `{"item":{"description":"recovered"}}`)
					replaceTestSymlink(t, fixture.linkPath, "v2.json")
				}
				_, reloaded, err = reloadAPIConfigGraphIfChanged(fixture.rootPath, observed)
				if err != nil || !reloaded {
					t.Fatalf("recovery: reloaded=%t err=%v", reloaded, err)
				}
				if got := currentSQLFiles()[fixture.apiName].Description; got != "recovered" {
					t.Fatalf("description=%q, want recovered", got)
				}
			})
		}
	}
}

func TestReloadAPIConfigGraphRetargetsDirectorySymlink(t *testing.T) {
	dir := t.TempDir()
	linkPath := filepath.Join(dir, "current")
	rootPath := filepath.Join(linkPath, "api.json")
	for _, version := range []string{"v1", "v2"} {
		writeTestFile(t, filepath.Join(dir, version, "api.json"), `{"sub":{"type":"include","path":"child.json"}}`)
		writeTestFile(t, filepath.Join(dir, version, "child.json"), `{"item":{"description":"`+version+`"}}`)
	}
	replaceTestSymlink(t, linkPath, "v1")
	initial := loadTestAPIConfig(t, rootPath)
	setTestAPISnapshot(t, initial.Snapshot)
	replaceTestSymlink(t, linkPath, "v2")
	_, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err != nil || !reloaded {
		t.Fatalf("directory symlink switch: reloaded=%t err=%v", reloaded, err)
	}
	if got := currentSQLFiles()["sub/item"].Description; got != "v2" {
		t.Fatalf("description=%q, want v2", got)
	}
}

func TestWebSocketAPIChecks(t *testing.T) {
	const allow = `({success:true,status:200});`
	for _, test := range []struct {
		name, paramResult, outResult         string
		sql, bodyError, paramOnly, checkOnly bool
		missingCheck, legacyCheck            bool
		wantBody, wantOut                    bool
		wantStatus                           int
	}{
		{name: "script", paramResult: allow, outResult: allow, wantBody: true, wantOut: true},
		{name: "sql", paramResult: allow, outResult: allow, sql: true, wantBody: true, wantOut: true},
		{name: "input_rejected", paramResult: `({success:false,status:403,error:"denied"});`, outResult: allow, wantStatus: 403},
		{name: "input_exception", paramResult: `throw new Error("input error");`, outResult: allow, wantStatus: 500},
		{name: "input_export_exception", paramResult: `({get success(){throw new Error("input export error");}});`, outResult: allow, wantStatus: 500},
		{name: "body_exception", paramResult: allow, outResult: allow, bodyError: true, wantBody: true, wantStatus: 500},
		{name: "output_rejected", paramResult: allow, outResult: `({success:false,status:409,error:"denied"});`, wantBody: true, wantOut: true, wantStatus: 409},
		{name: "output_exception", paramResult: allow, outResult: `throw new Error("output error");`, wantBody: true, wantOut: true, wantStatus: 500},
		{name: "output_export_exception", paramResult: allow, outResult: `({get success(){throw new Error("output export error");}});`, wantBody: true, wantOut: true, wantStatus: 500},
		{name: "missing_body", paramResult: allow, outResult: `({success:false,status:409,error:"denied"});`, paramOnly: true, wantStatus: 500},
		{name: "check_only_without_body", paramResult: allow, outResult: allow, paramOnly: true, checkOnly: true, wantStatus: 200},
		{name: "check_only", paramResult: allow, outResult: allow, checkOnly: true, wantStatus: 200},
		{name: "check_only_without_param_check", outResult: allow, checkOnly: true, missingCheck: true, wantStatus: 404},
		{name: "check_only_with_legacy_check", paramResult: allow, outResult: allow, checkOnly: true, legacyCheck: true, wantStatus: 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			testDB := setTestSQLiteDB(t)
			if _, err := testDB.Exec(`CREATE TABLE executed (value INTEGER);`); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			marker := func(stage string) string {
				return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("done"), %q);`, filepath.Join(dir, stage))
			}
			input := marker("param") + `
if (nyanAllParams.api !== "sub/target" || nyanAllParams.value !== 7) throw new Error("Wrong API parameters");
nyanAllParams.checked = true;
` + test.paramResult
			output := marker("out")
			if !test.paramOnly {
				output += `
const result = JSON.parse(nyanAllParams.nyan_output.body);
if (!nyanAllParams.checked || (result.value !== 7 && (!result.result || result.result[0].value !== 7))) {
  throw new Error("Wrong output check context");
}
`
			}
			output += test.outResult
			target := APIConfig{OutCheck: writeTestScript(t, output)}
			if test.legacyCheck {
				target.Check = writeTestScript(t, input)
			} else if !test.missingCheck {
				target.ParamCheck = writeTestScript(t, input)
			}
			if test.sql {
				sqlFile := filepath.Join(dir, "run.sql")
				writeTestFile(t, sqlFile, `INSERT INTO executed (value) VALUES (/*value*/0) RETURNING value;`)
				target.SQL = []string{sqlFile}
			} else if !test.paramOnly {
				body := marker("body") + `
if (!nyanAllParams.checked) throw new Error("paramCheck did not run before the body");
({value:nyanAllParams.value});
`
				if test.bodyError {
					body = marker("body") + `throw new Error("body error");`
				}
				target.Script = writeTestScript(t, body)
			}
			if test.checkOnly {
				target.Push = "events"
			}
			setTestSQLFiles(t, map[string]APIConfig{
				"channel": {}, "sub/target": target,
				"healthy": {Script: writeTestScript(t, `({value:9});`)},
				"events":  {Script: writeTestScript(t, marker("push")+`({value:1});`)},
			})
			conn, _ := newWebSocketAPITestClient(t, true)
			params := map[string]interface{}{"api": "sub/target", "value": 7}
			if test.checkOnly {
				params["nyan_mode"] = "checkOnly"
			}
			if err := conn.WriteJSON(params); err != nil {
				t.Fatal(err)
			}
			response := readWebSocketAPIResponse(t, conn)
			if test.wantStatus != 0 {
				if response["status"] != float64(test.wantStatus) {
					t.Fatalf("response = %#v, want status %d", response, test.wantStatus)
				}
				if _, leaked := response["value"]; leaked {
					t.Fatalf("unchecked body leaked: %#v", response)
				}
			} else if test.sql {
				if response["success"] != true || response["result"].([]interface{})[0].(map[string]interface{})["value"] != float64(7) {
					t.Fatalf("SQL result = %#v", response)
				}
			} else if response["value"] != float64(7) {
				t.Fatalf("script result = %#v", response)
			}
			for stage, want := range map[string]bool{"param": !test.missingCheck, "body": test.wantBody && !test.sql, "out": test.wantOut, "push": false} {
				_, err := os.Stat(filepath.Join(dir, stage))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if (err == nil) != want {
					t.Errorf("%s executed=%v, want %v", stage, err == nil, want)
				}
			}
			if test.sql {
				var count int
				if err := testDB.QueryRow(`SELECT COUNT(*) FROM executed;`).Scan(&count); err != nil || count != 1 {
					t.Fatalf("SQL body execution count=%d, err=%v", count, err)
				}
			}
			// Each call selects its own API; a rejected call keeps the connection usable.
			if err := conn.WriteJSON(map[string]interface{}{"api": "healthy"}); err != nil {
				t.Fatal(err)
			}
			if next := readWebSocketAPIResponse(t, conn); next["value"] != float64(9) {
				t.Fatalf("next call failed: %#v", next)
			}
		})
	}
}

func TestWebSocketAPIRequestValidation(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{
		"api": {},
		"job": {Type: apiTypeSchedule}, "client": {Type: apiTypeWSClient},
	})
	for _, test := range []struct {
		message       string
		authenticated bool
		status        int
	}{
		{`{"api":"api"}`, false, 401},
		{`{"api":null}`, true, 400}, {`{"api":" "}`, true, 400},
		{`invalid`, true, 400}, {`[]`, true, 400}, {`null`, true, 400},
		{`{"api":"missing"}`, true, 404},
		{`{"api":"job"}`, true, 404}, {`{"api":"client"}`, true, 404},
		{`{"api":"api","mcp_principal":{}}`, true, 400},
		{`{"api":"api","nyan_request":{}}`, true, 400},
		{`{"api":"api","nyan_guard":{}}`, true, 400},
		{`{"heartbeat":true}`, false, 0},
	} {
		t.Run(test.message, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/channel", nil)
			if test.authenticated {
				request.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
			}
			response := executeWebSocketAPIMessage(request, []byte(test.message))
			if test.status == 0 {
				if response != nil {
					t.Fatalf("non-API message produced a response: %s", response)
				}
				return
			}
			if got := decodeTestJSONObject(t, response); got["status"] != float64(test.status) {
				t.Fatalf("response=%s, want status %d", response, test.status)
			}
		})
	}
}

func TestWebSocketAPIRepliesAndPushShareConnection(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	setTestSQLFiles(t, map[string]APIConfig{"channel": {}, "api": {Script: writeTestScript(t, `({reply:true});`)}})
	conn, testHub := newWebSocketAPITestClient(t, true)
	const count = 30
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for i := 0; i < count; i++ {
			testHub.Broadcast("channel", []byte(`{"push":true}`))
		}
	}()
	t.Cleanup(func() { waitForSignal(t, finished, "concurrent Push completion") })
	for i := 0; i < count; i++ {
		if err := conn.WriteJSON(map[string]interface{}{"api": "api"}); err != nil {
			t.Fatal(err)
		}
	}
	var replies, pushes int
	for i := 0; i < 2*count; i++ {
		response := readWebSocketAPIResponse(t, conn)
		if response["reply"] == true {
			replies++
		}
		if response["push"] == true {
			pushes++
		}
	}
	if replies != count || pushes != count {
		t.Fatalf("replies=%d, pushes=%d", replies, pushes)
	}
}

func newWebSocketAPITestClient(t *testing.T, authenticated bool) (*websocket.Conn, *Hub) {
	t.Helper()
	oldHub := hub
	testHub := NewHub()
	hub = testHub
	t.Cleanup(func() { hub = oldHub })
	finished := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- struct{}{} }()
		unifiedHandler(w, r)
	}))
	t.Cleanup(server.Close)
	header := http.Header{"Origin": []string{server.URL}}
	if authenticated {
		request := httptest.NewRequest(http.MethodGet, server.URL, nil)
		request.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
		header.Set("Authorization", request.Header.Get("Authorization"))
	}
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/channel", header)
	if err != nil {
		if response != nil {
			_ = response.Body.Close()
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(); waitForSignal(t, finished, "WebSocket API handler exit") })
	waitForCondition(t, "WebSocket API subscription", func() bool {
		testHub.mu.Lock()
		defer testHub.mu.Unlock()
		return len(testHub.clients["channel"]) == 1
	})
	return conn, testHub
}

func readWebSocketAPIResponse(t *testing.T, conn *websocket.Conn) map[string]interface{} {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	messageType, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if messageType != websocket.TextMessage {
		t.Fatalf("response message type=%d", messageType)
	}
	return decodeTestJSONObject(t, message)
}

func TestUnifiedHandlerWebSocketReceivesPushFromIncludedAPI(t *testing.T) {
	for _, mount := range []string{"", "sub/", "sub/admin/"} {
		t.Run("mount="+mount, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t)
			dir := t.TempDir()
			root := filepath.Join(dir, "api.json")
			writeTestFile(t, filepath.Join(dir, "list.sql"), `SELECT 7 AS value;`)
			writeTestFile(t, filepath.Join(dir, "emit.js"), `JSON.stringify({success:true});`)
			channel := mount + "listItems"
			leaf := fmt.Sprintf(`{"listItems":{"sql":["list.sql"]},"emit":{"script":"emit.js","push":%q}}`, channel)
			switch mount {
			case "":
				writeTestFile(t, root, leaf)
			case "sub/":
				writeTestFile(t, root, `{"sub":{"type":"include","path":"child.json"}}`)
				writeTestFile(t, filepath.Join(dir, "child.json"), leaf)
			case "sub/admin/":
				writeTestFile(t, root, `{"sub":{"type":"include","path":"child.json"}}`)
				writeTestFile(t, filepath.Join(dir, "child.json"), `{"admin":{"type":"include","path":"grandchild.json"}}`)
				writeTestFile(t, filepath.Join(dir, "grandchild.json"), leaf)
			}
			loaded := loadTestAPIConfig(t, root)
			setTestAPISnapshot(t, loaded.Snapshot)
			oldHub := hub
			testHub := NewHub()
			hub = testHub
			t.Cleanup(func() { hub = oldHub })
			finished := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if isWebSocketRequest(r) {
					defer func() { finished <- struct{}{} }()
				}
				unifiedHandler(w, r)
			}))
			t.Cleanup(server.Close)
			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/" + channel
			conn, response, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{server.URL}})
			if err != nil {
				status := 0
				if response != nil {
					status = response.StatusCode
					_ = response.Body.Close()
				}
				t.Fatalf("WebSocket handshake failed: HTTP %d: %v", status, err)
			}
			t.Cleanup(func() {
				_ = conn.Close()
				waitForSignal(t, finished, "WebSocket handler exit")
			})
			waitForCondition(t, "WebSocket client registration", func() bool {
				testHub.mu.Lock()
				defer testHub.mu.Unlock()
				return len(testHub.clients[channel]) == 1
			})
			req, err := http.NewRequest(http.MethodPost, server.URL+"/"+mount+"emit", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
			client := server.Client()
			client.Timeout = 3 * time.Second
			httpResponse, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(httpResponse.Body)
			_ = httpResponse.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if httpResponse.StatusCode != http.StatusOK {
				t.Fatalf("emitter: HTTP %d: %s", httpResponse.StatusCode, body)
			}
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			messageType, message, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("Push read failed: %v", err)
			}
			if messageType != websocket.TextMessage || string(message) != `{"success":true,"status":200,"result":[{"value":7}]}` {
				t.Fatalf("unexpected Push: type=%d body=%s", messageType, message)
			}
		})
	}
}

func TestWebSocketEndpointConfiguredUsesCompleteAPIName(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{
		"top": {}, "sub/list": {}, "sub/admin/list": {}, "direct/name": {},
		"sub/scheduled": {Type: apiTypeSchedule},
		"sub/assets":    {Type: apiTypePublic},
		"sub/mcp":       {Type: apiTypeMCP},
		"client":        {Type: apiTypeWSClient, ConnectURL: "ws://localhost:8443/legacy/channel"},
	})
	for _, test := range []struct {
		path string
		want bool
	}{
		{"/top", true}, {"/sub/list", true}, {"/sub/admin/list", true}, {"/direct/name", true},
		{"/missing", false}, {"/sub/missing", false},
		{"/sub/scheduled", false}, {"/sub/assets", false}, {"/sub/mcp", false}, {"/client", false},
		{"/sub/list/", false}, {"/top/", false}, {"//top", false}, {"/sub//list", false},
		{"/legacy/channel", true},
	} {
		t.Run(test.path, func(t *testing.T) {
			if got := webSocketEndpointConfigured(currentAPISnapshot(), test.path); got != test.want {
				t.Fatalf("allowed=%v want %v", got, test.want)
			}
		})
	}
}

func TestWebSocketConfiguration(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	for _, tc := range []struct {
		input string
		want  int
		bad   bool
	}{
		{`{}`, 128, false},
		{`{"websocket":null}`, 128, false},
		{`{"websocket":{}}`, 128, false},
		{`{"websocket":{"maxConnections":0}}`, 128, false},
		{`{"websocket":{"maxConnections":null}}`, 128, false},
		{`{"websocket":{"maxConnections":1}}`, 1, false},
		{`{"websocket":{"maxConnections":512}}`, 512, false},
		{fmt.Sprintf(`{"websocket":{"maxConnections":%d}}`, maxInt), maxInt, false},
		{`{"websocket":{"maxConnections":-1}}`, 0, true},
		{`{"websocket":{"maxConnections":1.5}}`, 0, true},
		{`{"websocket":{"maxConnections":"512"}}`, 0, true},
		{`{"websocket":{"maxConnections":true}}`, 0, true},
		{fmt.Sprintf(`{"websocket":{"maxConnections":%d}}`, uint64(maxInt)+1), 0, true},
		{`{"websocket":[]}`, 0, true},
		{`{"websocket":128}`, 0, true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var cfg Config
			err := json.Unmarshal([]byte(tc.input), &cfg)
			if tc.bad {
				if err == nil {
					t.Fatal("invalid WebSocket limit accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.WebSocket.connectionLimit(); got != tc.want {
				t.Fatalf("limit=%d want %d", got, tc.want)
			}
			// Even the maximum accepted integer must be usable at startup.
			slots := make(chan struct{}, cfg.WebSocket.connectionLimit())
			slots <- struct{}{}
			<-slots
		})
	}
}

func setTestWebSocketConnectionLimit(t *testing.T, input string) {
	t.Helper()
	var cfg Config
	if err := json.Unmarshal([]byte(input), &cfg); err != nil {
		t.Fatal(err)
	}
	old := websocketConnectionSlots
	websocketConnectionSlots = make(chan struct{}, cfg.WebSocket.connectionLimit())
	t.Cleanup(func() { websocketConnectionSlots = old })
}

type pausedWebSocketHandshakeBody struct {
	entered chan<- struct{}
	release <-chan struct{}
}

func (body *pausedWebSocketHandshakeBody) Read([]byte) (int, error) {
	body.entered <- struct{}{}
	<-body.release
	return 0, io.EOF
}

func (body *pausedWebSocketHandshakeBody) Close() error { return nil }

func TestWebSocketConnectionLimitPendingHandshakes(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		limit       int
	}{
		{"default", `{}`, 128},
		{"lowered", `{"websocket":{"maxConnections":2}}`, 2},
		{"raised", `{"websocket":{"maxConnections":129}}`, 129},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestWebSocketConnectionLimit(t, tc.input)
			resetJavascriptInclude(t)
			marker := filepath.Join(t.TempDir(), "checked")
			check := writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("done"), %q); ({success:true,status:200});`, marker))
			setTestSQLFiles(t, map[string]APIConfig{"first": {}, "second": {ParamCheck: check}})
			entered, release := make(chan struct{}, tc.limit), make(chan struct{})
			var pending sync.WaitGroup
			finish := sync.OnceFunc(func() { close(release); pending.Wait() })
			defer finish()
			for i := 0; i < tc.limit; i++ {
				pending.Add(1)
				go func() {
					defer pending.Done()
					// Invalid query ends the handshake after the body is released.
					req := httptest.NewRequest("GET", "/first?token=%ZZ", nil)
					req.Header.Set("Upgrade", "websocket")
					req.Body = &pausedWebSocketHandshakeBody{entered: entered, release: release}
					req.ContentLength = -1
					rec := httptest.NewRecorder()
					unifiedHandler(rec, req)
					if rec.Code != http.StatusBadRequest {
						t.Errorf("pending handshake status=%d want 400", rec.Code)
					}
				}()
			}
			for i := 0; i < tc.limit; i++ {
				waitForSignal(t, entered, "handshake body read")
			}
			probe := &admissionBodyProbe{reader: strings.NewReader("unread")}
			req := httptest.NewRequest("GET", "/second?nyan_mode=checkOnly", nil)
			req.Header.Set("Upgrade", "websocket")
			req.Body, req.ContentLength = probe, -1
			rec := httptest.NewRecorder()
			unifiedHandler(rec, req)
			if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != "too many WebSocket connections" {
				t.Fatalf("full limit: status=%d body=%s", rec.Code, rec.Body.String())
			}
			if probe.reads != 0 || probe.closed != 0 {
				t.Fatalf("busy handshake consumed body: reads=%d closed=%d", probe.reads, probe.closed)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("busy handshake ran paramCheck: %v", err)
			}
			finish()
			// All failed handshakes must release their slots. checkOnly must too.
			for i := 0; i <= tc.limit; i++ {
				req := httptest.NewRequest("GET", "/second?nyan_mode=checkOnly", nil)
				req.Header.Set("Upgrade", "websocket")
				rec := httptest.NewRecorder()
				unifiedHandler(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("released slot unavailable: status=%d body=%s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func TestWebSocketConnectionLimitEstablishedConnections(t *testing.T) {
	setTestWebSocketConnectionLimit(t, `{"websocket":{"maxConnections":1}}`)
	resetJavascriptInclude(t)
	deny := writeTestScript(t, `({success:false,status:403});`)
	setTestSQLFiles(t, map[string]APIConfig{"first": {}, "second": {}, "denied": {ParamCheck: deny}})
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })
	finished := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- struct{}{} }()
		unifiedHandler(w, r)
	}))
	t.Cleanup(server.Close)
	address := "ws" + strings.TrimPrefix(server.URL, "http")
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	dial := func(path string, want int) *websocket.Conn {
		t.Helper()
		conn, response, err := dialer.Dial(address+path, nil)
		if conn != nil {
			t.Cleanup(func() { _ = conn.Close() })
		}
		if response == nil {
			t.Fatalf("no handshake response: %v", err)
		}
		_ = response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("handshake %s: status=%d want %d err=%v", path, response.StatusCode, want, err)
		}
		if want == http.StatusSwitchingProtocols && (err != nil || conn == nil) {
			t.Fatalf("connection failed: %v", err)
		}
		return conn
	}
	// Rejected checks and failed upgrades must not consume the only slot.
	dial("/denied", http.StatusForbidden)
	waitForSignal(t, finished, "denied connection exit")
	req := httptest.NewRequest("GET", "/first", nil)
	req.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()
	unifiedHandler(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid upgrade status=%d want 400", rec.Code)
	}
	first := dial("/first", http.StatusSwitchingProtocols)
	dial("/second", http.StatusServiceUnavailable)
	waitForSignal(t, finished, "busy connection exit")
	_ = first.Close()
	waitForSignal(t, finished, "first connection exit")
	second := dial("/second", http.StatusSwitchingProtocols)
	_ = second.Close()
	waitForSignal(t, finished, "second connection exit")
}

func TestWebSocketConnectionChecks(t *testing.T) {
	const allow = `({success:true,status:200,result:{checked:true}});`
	const deny = `({success:false,status:403,result:{reason:"denied"},error:"denied"});`
	const originCheck = `const allowed = nyanRequest.headers.origin === "https://trusted.example";
({success:allowed,status:allowed ? 200 : 403,result:{checked:true}});`
	for _, test := range []struct {
		name, script, query, path, origin string
		status                            int
		legacyCheck, noCheck, missingFile bool
	}{
		{name: "allow", script: allow, status: 101},
		{name: "allow_non_200", script: `({success:true,status:201});`, status: 101},
		{name: "deny", script: deny, status: 403},
		{name: "exception", script: `throw new Error("private check detail");`, status: 500},
		{name: "export_exception", script: `({get success(){throw new Error("private check detail");}});`, status: 500},
		{name: "missing_file", missingFile: true, status: 500},
		{name: "missing_status", script: `({success:true});`, status: 500},
		{name: "informational_status", script: `({success:true,status:101});`, status: 500},
		{name: "invalid_status", script: `({success:false,status:600});`, status: 500},
		{name: "fractional_status", script: `({success:true,status:200.5});`, status: 500},
		{name: "invalid_json", script: `"not JSON";`, status: 500},
		{name: "check_only", script: allow, query: "&nyan_mode=checkOnly", status: 200},
		{name: "check_only_denied", script: deny, query: "&nyan_mode=checkOnly", status: 403},
		{name: "check_only_unset", noCheck: true, query: "&nyan_mode=checkOnly", status: 404},
		{name: "invalid_mode", script: allow, query: "&nyan_mode=unknown", status: 400},
		{name: "duplicate_mode", script: allow, query: "&nyan_mode=checkOnly&nyan_mode=", status: 400},
		{name: "empty_mode", script: allow, query: "&nyan_mode=", status: 101},
		{name: "invalid_query", script: allow, query: "&token=%ZZ", status: 400},
		{name: "query_api_cannot_bypass", script: deny, query: "&api=unchecked", status: 403},
		{name: "no_check", noCheck: true, status: 101},
		{name: "legacy_check", script: deny, legacyCheck: true, status: 403},
		{name: "legacy_subscription", path: "/legacy/channel", noCheck: true, status: 101},
		{name: "legacy_subscription_foreign_origin", path: "/legacy/channel", noCheck: true, origin: "https://foreign.example", status: 101},
		{name: "legacy_check_only", path: "/legacy/channel", noCheck: true, query: "&nyan_mode=checkOnly", status: 404},
		{name: "foreign_origin_allowed", script: allow, origin: "https://foreign.example", status: 101},
		{name: "foreign_origin_no_check", noCheck: true, origin: "https://foreign.example", status: 101},
		{name: "null_origin_no_check", noCheck: true, origin: "null", status: 101},
		{name: "origin_check_allows", script: originCheck, origin: "https://trusted.example", status: 101},
		{name: "origin_check_denies", script: originCheck, origin: "https://foreign.example", status: 403},
		{name: "origin_check_denies_missing", script: originCheck, status: 403},
		{name: "origin_check_only", script: originCheck, origin: "https://trusted.example", query: "&nyan_mode=checkOnly", status: 200},
		{name: "unknown_endpoint", script: allow, path: "/unknown", status: 404},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetJavascriptInclude(t)
			dir := t.TempDir()
			marker := func(stage string) string {
				return fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("done"), %q);`, filepath.Join(dir, stage))
			}
			target := APIConfig{
				Script:   writeTestScript(t, marker("body")+`({success:true});`),
				OutCheck: writeTestScript(t, marker("out")+allow), Push: "events",
			}
			if !test.noCheck {
				target.ParamCheck = writeTestScript(t, marker("param")+`
if (nyanAllParams.api !== "sub/events" || nyanAllParams.token !== "secret" ||
    JSON.stringify(nyanAllParams.tag) !== '["a","b"]') throw new Error("wrong connection parameters");
`+test.script)
			}
			if test.legacyCheck {
				target.Check, target.ParamCheck = target.ParamCheck, ""
			}
			if test.missingFile {
				target.ParamCheck = filepath.Join(dir, "missing.js")
			}
			setTestSQLFiles(t, map[string]APIConfig{
				"sub/events": target, "unchecked": {},
				"events": {Script: writeTestScript(t, marker("push")+allow)},
				"client": {Type: apiTypeWSClient, ConnectURL: "ws://localhost/legacy/channel"},
			})
			oldHub := hub
			testHub := NewHub()
			hub = testHub
			t.Cleanup(func() { hub = oldHub })
			finished := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { finished <- struct{}{} }()
				unifiedHandler(w, r)
			}))
			t.Cleanup(server.Close)
			path := test.path
			if path == "" {
				path = "/sub/events"
			}
			headers := http.Header{}
			if test.origin != "" {
				headers.Set("Origin", test.origin)
			}
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+path+"?token=secret&tag=a&tag=b"+test.query, headers)
			if conn != nil {
				t.Cleanup(func() { _ = conn.Close() })
			}
			if response == nil {
				t.Fatalf("no handshake response: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.status {
				t.Fatalf("status=%d want %d: %v", response.StatusCode, test.status, err)
			}
			if test.status == 101 {
				if err != nil || conn == nil {
					t.Fatalf("connection failed: %v", err)
				}
				waitForCondition(t, "checked subscription registration", func() bool {
					testHub.mu.Lock()
					defer testHub.mu.Unlock()
					return len(testHub.clients[strings.TrimPrefix(path, "/")]) == 1
				})
				_ = conn.Close()
			} else {
				if err == nil || conn != nil {
					t.Fatal("rejected connection was upgraded")
				}
				body, readErr := io.ReadAll(response.Body)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if test.status == 200 || test.status == 403 {
					result := decodeTestJSONObject(t, body)
					if _, exists := result["result"]; !exists {
						t.Fatalf("check result lost: %s", body)
					}
				}
				if strings.Contains(string(body), "private check detail") {
					t.Fatalf("exception detail exposed: %s", body)
				}
			}
			waitForSignal(t, finished, "connection check handler exit")
			testHub.mu.Lock()
			count := len(testHub.connections)
			testHub.mu.Unlock()
			if count != 0 {
				t.Fatalf("connections remaining: %d", count)
			}
			wantParam := !test.noCheck && !test.missingFile && test.path == "" && test.status != 400
			for stage, want := range map[string]bool{"param": wantParam, "body": false, "out": false, "push": false} {
				_, statErr := os.Stat(filepath.Join(dir, stage))
				if statErr != nil && !os.IsNotExist(statErr) {
					t.Fatal(statErr)
				}
				if (statErr == nil) != want {
					t.Fatalf("%s executed=%v want %v", stage, statErr == nil, want)
				}
			}
		})
	}
}

func TestWebSocketConnectionCheckDoesNotReplaceMessageCheck(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	setTestSQLFiles(t, map[string]APIConfig{
		"channel": {
			ParamCheck: writeTestScript(t, `({success:nyanAllParams.token === undefined,status:nyanAllParams.token === undefined ? 200 : 403});`),
			Script:     writeTestScript(t, `({value:"executed"});`),
		},
	})
	conn, _ := newWebSocketAPITestClient(t, true)
	if err := conn.WriteJSON(map[string]interface{}{"api": "channel", "token": "rejected"}); err != nil {
		t.Fatal(err)
	}
	response := readWebSocketAPIResponse(t, conn)
	if response["status"] != float64(403) || response["success"] != false {
		t.Fatalf("message check bypassed after accepted connection: %#v", response)
	}
	if err := conn.WriteJSON(map[string]interface{}{"api": "channel"}); err != nil {
		t.Fatal(err)
	}
	if response := readWebSocketAPIResponse(t, conn); response["value"] != "executed" {
		t.Fatalf("connection unusable after rejection: %#v", response)
	}
}

func TestWebSocketConnectionCheckUsesCapturedSnapshot(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	snapshot := &APIConfigSnapshot{Definitions: map[string]APIConfig{
		"channel": {ParamCheck: writeTestScript(t, `nyanCallMe({api:"nested",nyan_mode:"checkOnly"});`)},
		"nested":  {ParamCheck: writeTestScript(t, `({success:true,status:200,result:"captured"});`)},
	}}
	setTestSQLFiles(t, map[string]APIConfig{
		"nested": {ParamCheck: writeTestScript(t, `({success:false,status:403,result:"new"});`)},
	})
	request := httptest.NewRequest(http.MethodGet, "/channel?nyan_mode=checkOnly", nil)
	recorder := httptest.NewRecorder()
	if checkWebSocketConnection(snapshot, recorder, request) {
		t.Fatal("checkOnly allowed an upgrade")
	}
	response := decodeTestJSONObject(t, recorder.Body.Bytes())
	if recorder.Code != http.StatusOK || response["result"] != "captured" {
		t.Fatalf("check used a different configuration snapshot: %d %s", recorder.Code, recorder.Body.String())
	}
}

func contextTestRequest(method, path, contentType, body string) *http.Request {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	r.RemoteAddr = "[2001:db8::1]:1234"
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("User-Agent", "context-test")
	r.Header.Set("X-Forwarded-For", "127.0.0.1")
	r.Header.Add("X-Multi", "one")
	r.Header.Add("X-Multi", "two")
	r.AddCookie(&http.Cookie{Name: "session", Value: "real-cookie"})
	return r
}

func assertScriptRequestContext(t *testing.T, value interface{}, path string) map[string]interface{} {
	t.Helper()
	c, ok := value.(map[string]interface{})
	if !ok {
		t.Fatalf("request context: %#v", value)
	}
	if c["path"] != path || c["remoteIP"] != "2001:db8::1" || c["remoteAddress"] != "[2001:db8::1]:1234" || c["userAgent"] != "context-test" {
		t.Fatalf("wrong request origin: %#v", c)
	}
	if c["cookies"].(map[string]interface{})["session"] != "real-cookie" {
		t.Fatalf("wrong cookies: %#v", c)
	}
	headers := c["headers"].(map[string]interface{})
	if headers["user-agent"] != "context-test" || headers["User-Agent"] != "context-test" || len(headers["x-multi"].([]interface{})) != 2 {
		t.Fatalf("wrong headers: %#v", headers)
	}
	return c
}

func TestRequestContextHTTPInternalCallsAndPush(t *testing.T) {
	for _, route := range []string{"http", "root", "form", "query", "rpc"} {
		t.Run(route, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t).SetMaxOpenConns(4)
			oldHub := hub
			hub = NewHub()
			t.Cleanup(func() { hub = oldHub })
			headerCheck := `if (nyanGetRequestHeaders()["User-Agent"] !== "context-test") throw new Error("header context lost");`
			dir := t.TempDir()
			pushScript := func(name string) string {
				return writeTestScript(t, headerCheck+fmt.Sprintf(`
if (nyanAllParams.onlyInResult !== undefined || nyanAllParams.nyan_output !== undefined) throw new Error("result leaked into Push arguments");
nyanSaveFile(nyanBase64Encode(JSON.stringify({params:nyanAllParams,request:nyanRequest})), %q);
nyanRequest.pushMutation = true;
({success:true});`, filepath.Join(dir, name)))
			}
			setTestSQLFiles(t, map[string]APIConfig{
				"parent": {
					ParamCheck: writeTestScript(t, headerCheck+`
if (nyanRequest.remoteIP !== "2001:db8::1") throw new Error("spoofed request");
nyanRequest.checkMarker = true;
if (nyanAllParams.nyan_request.checkMarker !== true) throw new Error("alias missing");
nyanAllParams.checked = true;
({success:true,status:200});`),
					Script: writeTestScript(t, headerCheck+`
const args = {api:"child", id:2, nyan_request:{remoteIP:"forged"}};
const child = nyanCallMe(args);
if (args.nyan_request.remoteIP !== "forged") throw new Error("caller arguments mutated");
if (!nyanAllParams.checked || !nyanRequest.checkMarker || nyanRequest.pushMutation) throw new Error("context changed");
({success:true,child:child,request:nyanRequest,onlyInResult:true});`),
					OutCheck: writeTestScript(t, headerCheck+`if (!nyanRequest.checkMarker) throw new Error("outCheck lost context"); ({success:true,status:200});`),
					Push:     "parentEvents",
				},
				"child": {Script: writeTestScript(t, headerCheck+`
if (nyanAllParams.parentOnly !== undefined || nyanAllParams.checked !== undefined) throw new Error("implicit business arguments");
if (nyanAllParams.id !== 2 || !nyanRequest.checkMarker) throw new Error("child input changed");
({request:nyanRequest,id:nyanAllParams.id});`), Push: "childEvents"},
				"parentEvents": {Script: pushScript("parent.json")},
				"childEvents":  {Script: pushScript("child.json")},
			})
			path, method, contentType := "/parent", "POST", "application/json"
			body := `{"id":1,"parentOnly":true,"nyan_request":{"remoteIP":"forged"}}`
			switch route {
			case "root":
				path = "/"
				body = `{"api":"parent","id":1,"parentOnly":true,"nyan_request":{"remoteIP":"forged"}}`
			case "form":
				contentType = "application/x-www-form-urlencoded"
				body = "id=1&parentOnly=true&nyan_request=forged"
			case "query":
				method = "GET"
				contentType = ""
				body = ""
			case "rpc":
				path = "/rpc"
				body = `{"jsonrpc":"2.0","id":1,"method":"parent","params":{"id":1,"parentOnly":true,"nyan_request":{"remoteIP":"forged"}}}`
			}
			r := contextTestRequest(method, path+"?q=one&q=two&nyan_request=forged", contentType, body)
			w := httptest.NewRecorder()
			if route == "rpc" {
				handleJSONRPC(w, r)
			} else {
				handleRequest(w, r)
			}
			if w.Code != 200 {
				t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
			}
			response := decodeTestJSONObject(t, w.Body.Bytes())
			if route == "rpc" {
				response = response["result"].(map[string]interface{})
			}
			ctx := assertScriptRequestContext(t, response["request"], path)
			if ctx["method"] != method || ctx["checkMarker"] != true || ctx["body"] != body {
				t.Fatalf("context: %#v", ctx)
			}
			if len(ctx["query"].(map[string]interface{})["q"].([]interface{})) != 2 {
				t.Fatal("query values lost")
			}
			if route == "form" && ctx["form"].(map[string]interface{})["id"] != "1" {
				t.Fatal("form lost")
			}
			if contentType == "application/json" && ctx["json"] == nil {
				t.Fatal("JSON lost")
			}
			assertScriptRequestContext(t, response["child"].(map[string]interface{})["request"], path)
			for _, name := range []string{"parent", "child"} {
				b, err := os.ReadFile(filepath.Join(dir, name+".json"))
				if err != nil {
					t.Fatal(err)
				}
				pushed := decodeTestJSONObject(t, b)
				assertScriptRequestContext(t, pushed["request"], path)
				p := pushed["params"].(map[string]interface{})
				if p["api"] != name+"Events" {
					t.Fatalf("Push api: %#v", p)
				}
				if name == "child" && (p["id"] != float64(2) || p["parentOnly"] != nil) {
					t.Fatalf("child Push args: %#v", p)
				}
				if name == "parent" && route != "query" && p["parentOnly"] == nil {
					t.Fatalf("parent Push args lost: %#v", p)
				}
			}
		})
	}
}

func TestRequestContextWebSocketAndPublic(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	check := writeTestScript(t, `({success:true,status:200,result:nyanRequest});`)
	setTestSQLFiles(t, map[string]APIConfig{"events": {ParamCheck: check}, "target": {Script: writeTestScript(t, `({request:nyanRequest});`)}})
	r := contextTestRequest("GET", "/events?nyan_mode=checkOnly&nyan_request=forged", "", "")
	r.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
	w := httptest.NewRecorder()
	if checkWebSocketConnection(currentAPISnapshot(), w, r) {
		t.Fatal("checkOnly upgraded")
	}
	assertScriptRequestContext(t, decodeTestJSONObject(t, w.Body.Bytes())["result"], "/events")
	response := executeWebSocketAPIMessage(r, []byte(`{"api":"target"}`))
	assertScriptRequestContext(t, decodeTestJSONObject(t, response)["request"], "/events")
	response = executeWebSocketAPIMessage(r, []byte(`{"api":"target","nyan_request":{}}`))
	if decodeTestJSONObject(t, response)["status"] != float64(400) {
		t.Fatal("reserved message accepted")
	}
	w = httptest.NewRecorder()
	r = contextTestRequest("GET", "/assets?nyan_mode=checkOnly&nyan_request=forged", "", "")
	handlePublicRequestWithSnapshot(currentAPISnapshot(), w, r, "assets", "", APIConfig{Path: t.TempDir(), ParamCheck: check})
	assertScriptRequestContext(t, decodeTestJSONObject(t, w.Body.Bytes())["result"], "/assets")
}

func TestRequestContextMCPTransports(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t).SetMaxOpenConns(4)
	setTestSQLFiles(t, map[string]APIConfig{
		"tool":  {ParamCheck: writeTestScript(t, `const nyanInputSchema={type:"object"};({success:true,status:200});`), Script: writeTestScript(t, `nyanCallMe({api:"child",nyan_request:{remoteIP:"forged"}});`)},
		"child": {Script: writeTestScript(t, `({request:nyanRequest});`)},
	})
	server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{Name: "tool", API: "tool"}}}
	message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":{"nyan_request":{"remoteIP":"forged"}}}}`
	r := contextTestRequest("POST", "/mcp", "application/json", message)
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
	w := httptest.NewRecorder()
	handleMCPRequestWithSnapshot(currentAPISnapshot(), w, r, "mcp", server)
	if w.Code != 200 {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
	}
	response := decodeTestJSONObject(t, w.Body.Bytes())["result"].(map[string]interface{})
	structured, ok := response["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("Tool failed: %#v", response)
	}
	ctx := assertScriptRequestContext(t, structured["request"], "/mcp")
	if ctx["body"] != message {
		t.Fatal("MCP body not preserved")
	}
	result, err := executeMCPToolForStdio(currentAPISnapshot(), server.Tools[0], map[string]interface{}{"nyan_request": map[string]interface{}{"remoteIP": "forged"}}, json.RawMessage(`1`))
	if err != nil {
		t.Fatal(err)
	}
	empty := result["structuredContent"].(map[string]interface{})["request"].(map[string]interface{})
	if len(empty) != 0 {
		t.Fatalf("stdio inherited HTTP context: %#v", empty)
	}
}

func TestRequestContextIsolationAndNoHTTPRequest(t *testing.T) {
	resetJavascriptInclude(t)
	// No global request state: independent VMs may read and mutate their own contexts concurrently.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := contextTestRequest("GET", fmt.Sprintf("/request%d", i), "", "")
			p, err := collectRequestParams(r)
			if err != nil {
				t.Error(err)
				return
			}
			vm := goja.New()
			registerNyanFuncs(vm, nil, p, nil)
			v, err := vm.RunString(`nyanRequest.marker=nyanRequest.path;nyanAllParams.nyan_request.marker;`)
			if err != nil || v.String() != r.URL.Path {
				t.Errorf("request mixing: %v %v", v, err)
			}
		}(i)
	}
	wg.Wait()
	vm := goja.New()
	registerNyanFuncs(vm, nil, nil, nil)
	v, err := vm.RunString(`JSON.stringify({request:nyanRequest,alias:nyanAllParams.nyan_request});`)
	if err != nil || v.String() != `{"request":{},"alias":{}}` {
		t.Fatalf("no-request VM: %v %v", v, err)
	}
}

func TestRequestContextOAuthAndTokenVerification(t *testing.T) {
	for _, route := range []string{"authorize", "token", "register", "metadata", "verify"} {
		t.Run(route, func(t *testing.T) {
			resetJavascriptInclude(t)
			setTestSQLiteDB(t)
			validate := `
if (nyanGetRequestHeaders()["User-Agent"] !== "context-test") throw new Error("OAuth header context lost");
if (nyanRequest.remoteIP !== "2001:db8::1" || nyanRequest.cookies.session !== "real-cookie" ||
    nyanRequest.headers["user-agent"] !== "context-test" || nyanAllParams.nyan_request.path !== nyanRequest.path) {
  throw new Error("OAuth lost actual request context");
}
`
			definition := APIConfig{
				ParamCheck: writeTestScript(t, validate+`({success:true,status:200,result:nyanRequest});`),
				Script:     writeTestScript(t, validate+`({status:200,body:{request:nyanRequest}});`),
				OutCheck:   writeTestScript(t, validate+`({success:true,status:200});`),
			}
			verify := definition
			verify.Script = writeTestScript(t, validate+`
if (nyanRequest.path !== "/mcp" || nyanRequest.json.method !== "tools/call" || nyanAllParams.nyan_mode !== undefined) throw new Error("wrong verification request");
({authenticated:true,principal:{user_id:"verified"}});`)
			server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125},
				OAuth: MCPOAuthConfig{Authorize: "authorize", Token: "token", Register: "register", AuthorizationServerMetadata: "metadata", VerifyAccess: "verify"},
				Tools: []MCPToolConfig{{Name: "tool", API: "tool"}},
			}
			setTestSQLFiles(t, map[string]APIConfig{"authorize": definition, "token": definition, "register": definition, "metadata": definition, "verify": verify, "mcp": server,
				"tool": {Script: writeTestScript(t, validate+`({request:nyanRequest,user:nyanAllParams.mcp_principal.user_id});`)},
			})
			if route == "verify" {
				message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":{"nyan_request":{"remoteIP":"forged"}}}}`
				r := contextTestRequest("POST", "/mcp", "application/json", message)
				r.Header.Set("Accept", "application/json, text/event-stream")
				r.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
				r.Header.Set("Authorization", "Bearer real-token")
				w := httptest.NewRecorder()
				handleMCPRequestWithSnapshot(currentAPISnapshot(), w, r, "mcp", server)
				response := decodeTestJSONObject(t, w.Body.Bytes())
				if w.Code != 200 {
					t.Fatalf("verification: %d %s", w.Code, w.Body.String())
				}
				toolResult, ok := response["result"].(map[string]interface{})["structuredContent"].(map[string]interface{})
				if !ok || toolResult["user"] != "verified" {
					t.Fatalf("verification/Tool failed: %#v", response)
				}
				assertScriptRequestContext(t, toolResult["request"], "/mcp")
				return
			}
			for _, checkOnly := range []bool{false, true} {
				method, contentType, body, role := "GET", "", "", "oauthAuthorize"
				switch route {
				case "token":
					method, contentType, body, role = "POST", "application/x-www-form-urlencoded", "nyan_request=forged&value=body", "oauthToken"
				case "register":
					method, contentType, body, role = "POST", "application/json", `{"nyan_request":{"remoteIP":"forged"},"value":"body"}`, "oauthRegister"
				case "metadata":
					role = "authorizationServerMetadata"
				}
				path := "/" + route + "?nyan_request=forged"
				if checkOnly {
					path += "&nyan_mode=checkOnly"
				}
				r := contextTestRequest(method, path, contentType, body)
				w := httptest.NewRecorder()
				handleMCPOAuthHTTPRequest(currentAPISnapshot(), w, r, "mcp", server, route, role)
				if w.Code != 200 {
					t.Fatalf("OAuth %s checkOnly=%t: %d %s", route, checkOnly, w.Code, w.Body.String())
				}
				response := decodeTestJSONObject(t, w.Body.Bytes())
				if route == "metadata" && !checkOnly {
					continue
				}
				key := "request"
				if checkOnly {
					key = "result"
				}
				ctx := assertScriptRequestContext(t, response[key], "/"+route)
				if ctx["body"] != body {
					t.Fatalf("OAuth body lost: %#v", ctx)
				}
				if route == "token" && ctx["form"].(map[string]interface{})["value"] != "body" {
					t.Fatal("OAuth form lost")
				}
				if route == "register" && ctx["json"].(map[string]interface{})["value"] != "body" {
					t.Fatal("OAuth JSON lost")
				}
			}
		})
	}
}

// getAPIArgumentTestTransport captures requests without sending them to an external service.
type getAPIArgumentTestTransport func(*http.Request) (*http.Response, error)

func (transport getAPIArgumentTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestNyanGetAPIArguments(t *testing.T) {
	originalTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	for _, tc := range []struct {
		name, arguments, wantUser, wantPass   string
		wantAuth, noArguments, transportError bool
		status                                int
	}{
		{name: "no_arguments", noArguments: true},
		{name: "url_only", arguments: `url`},
		{name: "empty_username", arguments: `url, ""`},
		{name: "empty_credentials", arguments: `url, "", ""`},
		{name: "username_only", arguments: `url, "alice"`, wantAuth: true, wantUser: "alice"},
		{name: "credentials", arguments: `url, "alice", "secret"`, wantAuth: true, wantUser: "alice", wantPass: "secret"},
		{name: "password_without_username", arguments: `url, "", "secret"`},
		{name: "explicit_undefined_username", arguments: `url, undefined, "secret"`, wantAuth: true, wantUser: "undefined", wantPass: "secret"},
		{name: "explicit_null_username", arguments: `url, null, "secret"`, wantAuth: true, wantUser: "null", wantPass: "secret"},
		{name: "explicit_undefined_password", arguments: `url, "alice", undefined`, wantAuth: true, wantUser: "alice", wantPass: "undefined"},
		{name: "explicit_null_password", arguments: `url, "alice", null`, wantAuth: true, wantUser: "alice", wantPass: "null"},
		{name: "extra_argument", arguments: `url, "alice", "secret", "ignored"`, wantAuth: true, wantUser: "alice", wantPass: "secret"},
		{name: "http_404", arguments: `url`, status: http.StatusNotFound},
		{name: "http_500", arguments: `url`, status: http.StatusInternalServerError},
		{name: "transport_error", arguments: `url`, transportError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			http.DefaultTransport = getAPIArgumentTestTransport(func(request *http.Request) (*http.Response, error) {
				requests++
				if request.Method != http.MethodGet || request.URL.Scheme != "https" || request.URL.Host != "getapi.test" || request.URL.Path != "/data" {
					t.Errorf("unexpected request: %s %s", request.Method, request.URL)
				}
				query := request.URL.Query()
				if query.Get("name") != "猫 &+/?=" || query.Get("limit") != "10" || !reflect.DeepEqual(query["tag"], []string{"a", "b"}) {
					t.Errorf("query was not preserved: %#v", query)
				}
				if request.Body != nil && request.Body != http.NoBody {
					t.Error("GET unexpectedly contains a request body")
				}
				user, pass, ok := request.BasicAuth()
				if ok != tc.wantAuth || user != tc.wantUser || pass != tc.wantPass {
					t.Errorf("BasicAuth=(%q, %q, %t), want (%q, %q, %t)", user, pass, ok, tc.wantUser, tc.wantPass, tc.wantAuth)
				}
				if !tc.wantAuth && request.Header.Get("Authorization") != "" {
					t.Error("unexpected Authorization header")
				}
				if tc.transportError {
					return nil, errors.New("getapi-test-offline")
				}
				status := tc.status
				if status == 0 {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("get-response")), Request: request}, nil
			})
			vm := goja.New()
			registerNyanFuncs(vm, nil, nil, nil)
			value, err := vm.RunString(`(function () {
				var url = "https://getapi.test/data?name=" + encodeURIComponent("猫 &+/?=") + "&limit=10&tag=a&tag=b";
				try {
					return JSON.stringify({result: nyanGetAPI(` + tc.arguments + `)});
				} catch (e) {
					return JSON.stringify({typeError: e instanceof TypeError, message: String(e)});
				}
			})()`)
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Result    *string `json:"result"`
				TypeError bool    `json:"typeError"`
				Message   string  `json:"message"`
			}
			if err := json.Unmarshal([]byte(value.String()), &result); err != nil {
				t.Fatal(err)
			}
			if tc.noArguments {
				if requests != 0 || result.Result != nil || !result.TypeError || result.Message != "TypeError: nyanGetAPI requires a URL" {
					t.Fatalf("result=%s requests=%d, want TypeError before sending", value, requests)
				}
				return
			}
			if requests != 1 {
				t.Fatalf("requests=%d, want 1", requests)
			}
			if tc.transportError && true {
				if result.Result != nil || result.TypeError || !strings.Contains(result.Message, "getapi-test-offline") {
					t.Fatalf("transport failure was not preserved: %s", value)
				}
				return
			}
			want := "get-response"
			if tc.transportError {
				want = ""
			}
			if result.Result == nil || *result.Result != want || result.Message != "" {
				t.Fatalf("result=%s, want response %q", value, want)
			}
		})
	}
}

func TestNyanJsonAPIArguments(t *testing.T) {
	originalTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	for _, functionName := range []string{"nyanJsonAPI", "nyanCallAPI"} {
		t.Run(functionName, func(t *testing.T) {
			for _, tc := range []struct {
				name, arguments, wantUser, wantPass string
				wantAuth                            bool
				wantAuthorization                   string
				wantHeaders                         map[string]string
			}{
				{name: "url_and_body", arguments: `url, body`},
				{name: "empty_username", arguments: `url, body, ""`},
				{name: "empty_credentials", arguments: `url, body, "", ""`},
				{name: "username_only", arguments: `url, body, "alice"`, wantAuth: true, wantUser: "alice"},
				{name: "credentials", arguments: `url, body, "alice", "secret"`, wantAuth: true, wantUser: "alice", wantPass: "secret"},
				{name: "password_without_username", arguments: `url, body, "", "secret"`},
				{name: "explicit_undefined_credentials", arguments: `url, body, undefined, undefined`, wantAuth: true, wantUser: "undefined", wantPass: "undefined"},
				{name: "explicit_null_credentials", arguments: `url, body, null, null`, wantAuth: true, wantUser: "null", wantPass: "null"},
				{name: "explicit_undefined_username", arguments: `url, body, undefined, "secret"`, wantAuth: true, wantUser: "undefined", wantPass: "secret"},
				{name: "explicit_null_username", arguments: `url, body, null, "secret"`, wantAuth: true, wantUser: "null", wantPass: "secret"},
				{name: "explicit_undefined_password", arguments: `url, body, "alice", undefined`, wantAuth: true, wantUser: "alice", wantPass: "undefined"},
				{name: "explicit_null_password", arguments: `url, body, "alice", null`, wantAuth: true, wantUser: "alice", wantPass: "null"},
				{name: "object_headers", arguments: `url, body, "alice", "secret", {"X-Nyan-Test":"yes", "X-Count":7}`, wantAuth: true, wantUser: "alice", wantPass: "secret", wantHeaders: map[string]string{"X-Nyan-Test": "yes", "X-Count": "7"}},
				{name: "json_headers", arguments: `url, body, "alice", "secret", '{"X-Nyan-Test":"json"}'`, wantAuth: true, wantUser: "alice", wantPass: "secret", wantHeaders: map[string]string{"X-Nyan-Test": "json"}},
				{name: "bearer_without_basic_auth", arguments: `url, body, "", "", {Authorization:"Bearer token"}`, wantAuthorization: "Bearer token"},
				{name: "object_headers_override", arguments: `url, body, "alice", "secret", {Authorization:"Bearer object-token", "Content-Type":"application/custom+json"}`, wantAuthorization: "Bearer object-token", wantHeaders: map[string]string{"Content-Type": "application/custom+json"}},
				{name: "json_headers_override", arguments: `url, body, "alice", "secret", '{"Authorization":"Bearer json-token"}'`, wantAuthorization: "Bearer json-token"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					const endpoint = "https://jsonapi.test/data?mode=full"
					const body = `{"message":"猫 & value"}`
					requests := 0
					http.DefaultTransport = getAPIArgumentTestTransport(func(request *http.Request) (*http.Response, error) {
						requests++
						if request.Method != http.MethodPost || request.URL.String() != endpoint {
							t.Errorf("unexpected request: %s %s", request.Method, request.URL)
						}
						data, err := io.ReadAll(request.Body)
						_ = request.Body.Close()
						if err != nil || string(data) != body {
							t.Errorf("request body=%q err=%v, want %q", data, err, body)
						}
						contentType := "application/json"
						if value, ok := tc.wantHeaders["Content-Type"]; ok {
							contentType = value
						}
						if got := request.Header.Get("Content-Type"); got != contentType {
							t.Errorf("Content-Type=%q, want %q", got, contentType)
						}
						user, pass, ok := request.BasicAuth()
						if ok != tc.wantAuth || user != tc.wantUser || pass != tc.wantPass {
							t.Errorf("BasicAuth=(%q, %q, %t), want (%q, %q, %t)", user, pass, ok, tc.wantUser, tc.wantPass, tc.wantAuth)
						}
						if !tc.wantAuth && request.Header.Get("Authorization") != tc.wantAuthorization {
							t.Errorf("Authorization=%q, want %q", request.Header.Get("Authorization"), tc.wantAuthorization)
						}
						for name, want := range tc.wantHeaders {
							if got := request.Header.Get(name); got != want {
								t.Errorf("header %s=%q, want %q", name, got, want)
							}
						}
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("post-response")), Request: request}, nil
					})
					vm := goja.New()
					registerNyanFuncs(vm, nil, nil, nil)
					if err := vm.Set("url", endpoint); err != nil {
						t.Fatal(err)
					}
					if err := vm.Set("body", body); err != nil {
						t.Fatal(err)
					}
					result, err := vm.RunString(functionName + "(" + tc.arguments + ")")
					if err != nil {
						t.Fatal(err)
					}
					if result.String() != "post-response" || requests != 1 {
						t.Fatalf("result=%s requests=%d, want response body from one request", result, requests)
					}
				})
			}
		})
	}
}

func TestCheckStatusContract(t *testing.T) {
	resetJavascriptInclude(t)
	for _, tc := range []struct {
		name, field string
		wantStatus  int
	}{
		{name: "missing"},
		{name: "null", field: `,"status":null`},
		{name: "string", field: `,"status":"200"`},
		{name: "boolean", field: `,"status":true`},
		{name: "array", field: `,"status":[]`},
		{name: "object", field: `,"status":{}`},
		{name: "zero", field: `,"status":0`},
		{name: "negative", field: `,"status":-1`},
		{name: "below_http", field: `,"status":99`},
		{name: "informational", field: `,"status":100`},
		{name: "below_minimum", field: `,"status":199`},
		{name: "fractional_below_minimum", field: `,"status":199.9`},
		{name: "fractional_success", field: `,"status":200.5`},
		{name: "fractional_upper_boundary", field: `,"status":599.9`},
		{name: "above_maximum", field: `,"status":600`},
		{name: "overflow", field: `,"status":1e100`},
		{name: "minimum", field: `,"status":200`, wantStatus: 200},
		{name: "created", field: `,"status":201`, wantStatus: 201},
		{name: "forbidden", field: `,"status":403`, wantStatus: 403},
		{name: "server_error", field: `,"status":500`, wantStatus: 500},
		{name: "maximum", field: `,"status":599`, wantStatus: 599},
		{name: "integral_decimal", field: `,"status":200.0`, wantStatus: 200},
		{name: "integral_exponent", field: `,"status":2e2`, wantStatus: 200},
		{name: "nan", field: `,"status":NaN`},
		{name: "infinity", field: `,"status":Infinity`},
		{name: "negative_infinity", field: `,"status":-Infinity`},
		{name: "undefined", field: `,"status":undefined`},
	} {
		for _, format := range []string{"object", "json_string"} {
			for _, success := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/success_%t", tc.name, format, success), func(t *testing.T) {
					body := fmt.Sprintf(`{"success":%t%s,"result":{"kept":[1,"value",null]}}`, success, tc.field)
					script := "(" + body + ");"
					wantStatus := tc.wantStatus
					if format == "json_string" {
						script = fmt.Sprintf("%q;", body)
						// Match NyanQL's integer JSON decoding, including literal notation.
						if tc.name == "integral_decimal" || tc.name == "integral_exponent" {
							wantStatus = 0
						}
					}
					gotSuccess, gotStatus, _, resultJSON, err := runCheckScriptWithSnapshot(nil, writeTestScript(t, script), nil, nil)
					var envelope struct {
						Result interface{} `json:"result"`
					}
					if err == nil {
						err = json.Unmarshal([]byte(resultJSON), &envelope)
					}
					gotResult := envelope.Result
					if wantStatus == 0 {
						if err == nil {
							t.Fatalf("invalid check status accepted: %s", body)
						}
						return
					}
					if err != nil || gotStatus != wantStatus || gotSuccess != success {
						t.Fatalf("success=%t status=%d err=%v, want success=%t status=%d", gotSuccess, gotStatus, err, success, wantStatus)
					}
					encoded, err := json.Marshal(gotResult)
					if err != nil || string(encoded) != `{"kept":[1,"value",null]}` {
						t.Fatalf("result changed: %s error=%v", encoded, err)
					}
				})
			}
		}
	}
}

func TestMCPBusinessResultAcrossTransports(t *testing.T) {
	for _, tc := range []struct {
		name, payload  string
		wantError      bool
		responseStatus int
	}{
		{name: "business_failure", payload: `{"success":false,"result":{"message":"在庫不足","remaining":0}}`, wantError: true},
		{name: "success", payload: `{"success":true,"result":"購入完了"}`},
		{name: "missing_success", payload: `{"result":"取得結果"}`},
		{name: "string_false", payload: `{"success":"false","result":"kept"}`},
		{name: "null_success", payload: `{"success":null,"result":"kept"}`},
		{name: "zero_success", payload: `{"success":0,"result":"kept"}`},
		{name: "empty_string_success", payload: `{"success":"","result":"kept"}`},
		{name: "nested_false", payload: `{"result":{"success":false}}`},
		{name: "array_success", payload: `{"success":[false],"result":"kept"}`},
		{name: "object_success", payload: `{"success":{"value":false},"result":"kept"}`},
		{name: "array_result", payload: `[{"success":false}]`},
		{name: "boolean_result", payload: `false`},
	} {
		for _, format := range []string{"object", "json_text"} {
			for _, transport := range []string{"http", "stdio"} {
				t.Run(tc.name+"/"+format+"/"+transport, func(t *testing.T) {
					script := "(" + tc.payload + ");"
					if format == "json_text" {
						script = fmt.Sprintf("%q;", tc.payload)
					}
					var response []byte

					resetJavascriptInclude(t)
					setTestSQLiteDB(t)
					snapshot := newAPIConfigSnapshot(map[string]APIConfig{"tool": {Script: writeTestScript(t, script), OutCheck: writeTestScript(t, `({success:true,status:200});`)}}, "", [sha256.Size]byte{})
					server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "tool"}}}
					const request = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tool","arguments":{}}}`
					if transport == "http" {
						rec := performTestMCPRequest(t, snapshot, server, request, "")
						if rec.Code != http.StatusOK {
							t.Fatalf("HTTP status=%d body=%s", rec.Code, rec.Body.String())
						}
						response = rec.Body.Bytes()
					} else {
						server.Transport = "stdio"
						input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}` + "\n" + `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + request + "\n"
						var output bytes.Buffer
						if err := serveMCPStdio(strings.NewReader(input), &output, snapshot, "test_mcp", server); err != nil {
							t.Fatal(err)
						}
						lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
						if len(lines) != 2 {
							t.Fatalf("stdio output=%s", output.String())
						}
						response = lines[1]
					}

					var envelope struct {
						Result map[string]interface{} `json:"result"`
						Error  json.RawMessage        `json:"error"`
					}
					if err := json.Unmarshal(response, &envelope); err != nil {
						t.Fatal(err)
					}
					if len(envelope.Error) > 0 || envelope.Result == nil {
						t.Fatalf("expected Tool result, got %s", response)
					}
					if (envelope.Result["isError"] == true) != tc.wantError {
						t.Fatalf("isError=%v want %t: %s", envelope.Result["isError"], tc.wantError, response)
					}
					var want interface{}
					if err := json.Unmarshal([]byte(tc.payload), &want); err != nil {
						t.Fatal(err)
					}
					content, ok := envelope.Result["content"].([]interface{})
					if !ok || len(content) != 1 {
						t.Fatalf("content=%v", envelope.Result["content"])
					}
					block, ok := content[0].(map[string]interface{})
					if !ok || block["type"] != "text" {
						t.Fatalf("content=%v", content)
					}
					text, ok := block["text"].(string)
					if !ok {
						t.Fatalf("text=%v", block["text"])
					}
					var got interface{}
					if err := json.Unmarshal([]byte(text), &got); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("text result changed: %s want %s", text, tc.payload)
					}
					structured, exists := envelope.Result["structuredContent"]
					_, wantObject := want.(map[string]interface{})
					if (exists && !reflect.DeepEqual(structured, want)) || (!exists && wantObject) {
						t.Fatalf("structured result changed: %v want %s", structured, tc.payload)
					}
				})
			}
		}
	}
}

// A passed output check preserves the API response; only success controls passage.
func TestCheckSuccessContract(t *testing.T) {
	for _, route := range []string{"http", "root", "jsonrpc"} {
		for _, tc := range []struct {
			name                   string
			param, main, out, want int
			checkOnly, push        bool
		}{
			{"param_created", 201, 201, -1, 201, false, true},
			{"param_forbidden", 403, 201, -1, 201, false, true},
			{"param_unavailable", 503, 201, -1, 201, false, true},
			{"out_keeps_created", 200, 201, 200, 201, false, true},
			{"out_created", 200, 200, 201, 200, false, true},
			{"out_forbidden", 200, 200, 403, 200, false, true},
			{"out_unavailable", 200, 200, 503, 200, false, true},
			{"out_preserves_status", 200, 201, -1, 201, false, true},
			{"out_no_content", 200, 201, 204, 201, false, true},
			{"out_reset_content", 200, 201, 205, 201, false, true},
			{"out_not_modified", 200, 201, 304, 201, false, true},
			{"out_keeps_redirect", 200, 302, 503, 302, false, true},
			{"out_keeps_failure", 200, 503, 200, 503, false, false},
			{"original_error_still_suppresses_push", 200, 403, 200, 403, false, false},
			{"no_out_check", 503, 200, 0, 200, false, true},
			{"check_only_created", 201, 200, 503, 201, true, false},
			{"check_only_unavailable", 503, 200, 201, 503, true, false},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				marker := filepath.Join(dir, "push")
				mainMarker := filepath.Join(dir, "main")
				outMarker := filepath.Join(dir, "out")
				param := fmt.Sprintf(`({success:true,status:%d,result:"checked"});`, tc.param)
				out := ""
				if tc.out != 0 {
					expression := fmt.Sprint(tc.out)
					if tc.out == -1 {
						expression = "nyanAllParams.nyan_output.status"
					}
					out = fmt.Sprintf(`MARK_OUT if(nyanAllParams.nyan_output.status!==%d) throw new Error("wrong output metadata"); ({success:true,status:%s,result:"must not replace body"});`, tc.main, expression)
				}

				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				out = strings.ReplaceAll(out, "MARK_OUT", fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q);`, outMarker))
				entry := APIConfig{ParamCheck: writeTestScript(t, param), Script: writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q); ({status:%d,value:"日本語"});`, mainMarker, tc.main)), Push: "events"}
				if out != "" {
					entry.OutCheck = writeTestScript(t, out)
				}
				setTestSQLFiles(t, map[string]APIConfig{"target": entry, "events": {Script: writeTestScript(t, fmt.Sprintf(`nyanSaveFile(nyanBase64Encode("ran"),%q); ({status:200});`, marker))}})

				path := "/target"
				if route == "root" {
					path = "/?api=target"
				}
				if tc.checkOnly {
					if route == "root" {
						path += "&nyan_mode=checkOnly"
					} else {
						path += "?nyan_mode=checkOnly"
					}
				}
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if route == "jsonrpc" {
					params := `{}`
					if tc.checkOnly {
						params = `{"nyan_mode":"checkOnly"}`
					}
					req = httptest.NewRequest(http.MethodPost, "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":42,"method":"target","params":`+params+`}`))
					req.Header.Set("Content-Type", "application/json")
				}
				rec := httptest.NewRecorder()
				if route == "jsonrpc" {
					handleJSONRPC(rec, req)
				} else {
					handleRequest(rec, req)
				}
				if rec.Code != tc.want {
					t.Fatalf("HTTP=%d want=%d body=%s", rec.Code, tc.want, rec.Body.String())
				}
				var body map[string]interface{}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if route == "jsonrpc" {
					if body["id"] != float64(42) || body["error"] != nil {
						t.Fatalf("wrong RPC envelope: %s", rec.Body.String())
					}
					body, _ = body["result"].(map[string]interface{})
				}
				if tc.checkOnly {
					if body["success"] != true || body["status"] != float64(tc.param) || body["result"] != "checked" {
						t.Fatalf("wrong checkOnly result: %v", body)
					}
				} else {
					if body["value"] != "日本語" || (route != "jsonrpc" && body["status"] != float64(tc.main)) {
						t.Fatalf("original body changed: %v", body)
					}
				}
				for _, m := range []struct {
					path string
					want bool
				}{{mainMarker, !tc.checkOnly}, {outMarker, !tc.checkOnly && tc.out != 0}, {marker, tc.push}} {
					data, err := os.ReadFile(m.path)
					if m.want {
						if err != nil || string(data) != "ran" {
							t.Fatalf("missing stage %s: %q %v", m.path, data, err)
						}
					} else if !os.IsNotExist(err) {
						t.Fatalf("unexpected stage %s: %q %v", m.path, data, err)
					}
				}
			})
		}
	}
}

func newCommonFileWriterTestVM(rootPath string) *goja.Runtime {
	vm := goja.New()
	registerNyanFuncs(vm, &APIConfigSnapshot{RootPath: rootPath}, nil, nil)
	return vm
}

func TestCommonFileWriters(t *testing.T) {
	for _, function := range []string{"nyanWriteTextFile", "nyanWriteBase64File"} {
		t.Run(function, func(t *testing.T) {
			for _, tc := range []struct{ name, text, want string }{
				{"unicode", "猫\n🌸\x00", "猫\n🌸\x00"},
				{"empty", "", ""},
				{"literal base64", "aGVsbG8=", "aGVsbG8="},
				{"json text", `{"ok":true}`, `{"ok":true}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dir := t.TempDir()
					vm := newCommonFileWriterTestVM(filepath.Join(dir, "api.json"))
					data := tc.text
					if function == "nyanWriteBase64File" {
						data = base64.StdEncoding.EncodeToString([]byte(data))
					}
					value, err := vm.RunString(fmt.Sprintf(`%s("nested/result.txt", %q)`, function, data))
					if err != nil || value.Export() != true {
						t.Fatalf("result=%v err=%v", value, err)
					}
					path := filepath.Join(dir, "nested", "result.txt")
					got, err := os.ReadFile(path)
					if err != nil || string(got) != tc.want {
						t.Fatalf("content=%q err=%v", got, err)
					}
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if info.Mode().Perm() != 0600 {
						t.Fatalf("mode=%o", info.Mode().Perm())
					}
					value, err = vm.RunString(fmt.Sprintf(`%s(%q, "")`, function, path))
					if err != nil || value.Export() != true {
						t.Fatalf("overwrite=%v err=%v", value, err)
					}
					got, err = os.ReadFile(path)
					if err != nil || len(got) != 0 {
						t.Fatalf("overwrite content=%q err=%v", got, err)
					}
					files, err := os.ReadDir(filepath.Dir(path))
					if err != nil || len(files) != 1 {
						t.Fatalf("temporary files remain: %v %v", files, err)
					}
				})
			}
			for _, tc := range []struct{ name, args string }{
				{"no args", ``}, {"missing data", `"file"`}, {"undefined path", `undefined,""`}, {"null path", `null,""`},
				{"number path", `1,""`}, {"object path", `{},""`}, {"array path", `[],""`}, {"empty path", `"",""`}, {"blank path", `" \t\n",""`},
				{"undefined data", `"file",undefined`}, {"null data", `"file",null`}, {"number data", `"file",1`}, {"boolean data", `"file",true`},
				{"object data", `"file",{}`}, {"array data", `"file",[]`}, {"boxed data", `"file",new String("")`},
				{"path coercion", `{toString(){throw new Error("coerced")}},""`}, {"data coercion", `"file",{toString(){throw new Error("coerced")}}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dir := t.TempDir()
					vm := newCommonFileWriterTestVM(filepath.Join(dir, "api.json"))
					got, err := vm.RunString(fmt.Sprintf(`(()=>{try{%s(%s);return "accepted"}catch(e){return e.name}})()`, function, tc.args))
					if err != nil || got.String() != "TypeError" {
						t.Fatalf("result=%v err=%v", got, err)
					}
					files, err := os.ReadDir(dir)
					if err != nil || len(files) != 0 {
						t.Fatalf("invalid call wrote files: %v %v", files, err)
					}
				})
			}
			t.Run("io failures preserve files", func(t *testing.T) {
				dir := t.TempDir()
				vm := newCommonFileWriterTestVM(filepath.Join(dir, "api.json"))
				existing := filepath.Join(dir, "existing")
				if err := os.WriteFile(existing, []byte("original"), 0644); err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{"existing/child", "."} {
					value, err := vm.RunString(fmt.Sprintf(`(()=>{try{%s(%q, "");return false}catch(e){return e instanceof Error}})()`, function, path))
					if err != nil || !value.ToBoolean() {
						t.Fatalf("path=%q result=%v err=%v", path, value, err)
					}
				}
				got, err := os.ReadFile(existing)
				if err != nil || string(got) != "original" {
					t.Fatalf("original=%q err=%v", got, err)
				}
				files, err := os.ReadDir(dir)
				if err != nil || len(files) != 1 {
					t.Fatalf("temporary files remain: %v %v", files, err)
				}
			})
			t.Run("missing root rejects relative accepts absolute", func(t *testing.T) {
				for _, root := range []string{"", "relative/api.json"} {
					vm := newCommonFileWriterTestVM(root)
					value, err := vm.RunString(fmt.Sprintf(`(()=>{try{%s("file", "");return false}catch(e){return e instanceof Error}})()`, function))
					if err != nil || !value.ToBoolean() {
						t.Fatalf("result=%v err=%v", value, err)
					}
					path := filepath.Join(t.TempDir(), "file")
					value, err = vm.RunString(fmt.Sprintf(`%s(%q, "")`, function, path))
					if err != nil || value.Export() != true {
						t.Fatalf("absolute=%v err=%v", value, err)
					}
					if _, err := os.Stat(path); err != nil {
						t.Fatal(err)
					}
				}
			})
			t.Run("captured root ignores cwd and reload", func(t *testing.T) {
				dir, other := t.TempDir(), t.TempDir()
				t.Chdir(other)
				snapshot := &APIConfigSnapshot{RootPath: filepath.Join(dir, "api.json")}
				vm := newCommonFileWriterTestVM(snapshot.RootPath)
				setTestAPISnapshot(t, &APIConfigSnapshot{RootPath: filepath.Join(other, "api.json")})
				got, err := vm.RunString(fmt.Sprintf(`%s("result", "")`, function))
				if err != nil || got.Export() != true {
					t.Fatalf("result=%v err=%v", got, err)
				}
				if _, err := os.Stat(filepath.Join(dir, "result")); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(other, "result")); !os.IsNotExist(err) {
					t.Fatalf("wrong base: %v", err)
				}
			})
		})
	}
	t.Run("binary and line breaks", func(t *testing.T) {
		dir := t.TempDir()
		vm := newCommonFileWriterTestVM(filepath.Join(dir, "api.json"))
		got, err := vm.RunString(`nyanWriteBase64File("binary", "AA\r\nH/")`)
		if err != nil || got.Export() != true {
			t.Fatalf("result=%v err=%v", got, err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "binary"))
		if err != nil || !bytes.Equal(data, []byte{0, 1, 255}) {
			t.Fatalf("binary=%v err=%v", data, err)
		}
	})
	for _, tc := range []struct{ name, data string }{
		{"invalid character", "%%%"}, {"partial valid input", "aGVsbG8=%%%"}, {"missing padding", "YQ"},
		{"URL safe", "AAH_"}, {"data URL", "data:text/plain;base64,YQ=="}, {"spaces", "Y Q=="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "existing")
			if err := os.WriteFile(path, []byte("original"), 0644); err != nil {
				t.Fatal(err)
			}
			vm := newCommonFileWriterTestVM(filepath.Join(dir, "api.json"))
			for _, dest := range []string{"existing", "new/invalid"} {
				got, err := vm.RunString(fmt.Sprintf(`(()=>{try{nyanWriteBase64File(%q,%q);return "accepted"}catch(e){return e.name}})()`, dest, tc.data))
				if err != nil || got.String() != "TypeError" {
					t.Fatalf("result=%v err=%v", got, err)
				}
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "original" {
				t.Fatalf("existing=%q err=%v", data, err)
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 {
				t.Fatalf("invalid Base64 created files: %v %v", files, err)
			}
		})
	}
}

func TestCommonFileWritersPreserveLegacy(t *testing.T) {
	dir := t.TempDir()
	vm := newCommonFileWriterTestVM(filepath.Join(dir, "api.json"))
	got, err := vm.RunString(`nyanSaveFile("aGVsbG8=", "legacy") === undefined`)
	if err != nil || !got.ToBoolean() {
		t.Fatalf("legacy=%v err=%v", got, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "legacy"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("legacy content=%q err=%v", data, err)
	}
}
func TestCommonFileWritersRestrictedRuntime(t *testing.T) {
	dir := t.TempDir()
	vm := newCommonFileWriterTestVM(filepath.Join(dir, "api.json"))
	restrictNyanRuntimeCapabilities(vm, []string{"sql", "crypto", "password"})
	for _, function := range []string{"nyanWriteTextFile", "nyanWriteBase64File"} {
		got, err := vm.RunString(fmt.Sprintf(`typeof %s`, function))
		if err != nil || got.String() != "undefined" {
			t.Fatalf("restricted=%v err=%v", got, err)
		}
		if _, err := vm.RunString(fmt.Sprintf(`%s("file", "")`, function)); err == nil {
			t.Fatal("restricted writer accepted")
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("restricted write: %v %v", files, err)
	}
}

func TestHostExecCommonContract(t *testing.T) {
	t.Run("missing argument TypeError", func(t *testing.T) {
		vm := newCommonFileWriterTestVM("")
		value, err := vm.RunString(`(()=>{try {nyanHostExec(); return false;} catch(e){return e instanceof TypeError && e.message === "nyanHostExec: command required";}})()`)
		if err != nil || !value.ToBoolean() {
			t.Fatalf("missing argument=%v err=%v", value, err)
		}
	})
	for _, exitCode := range []int{0, 7} {
		t.Run(fmt.Sprintf("object exit %d", exitCode), func(t *testing.T) {
			command := fmt.Sprintf("echo hello; echo problem >&2; exit %d", exitCode)
			if runtime.GOOS == "windows" {
				command = fmt.Sprintf("echo hello& echo problem 1>&2& exit /b %d", exitCode)
			}
			vm := newCommonFileWriterTestVM("")
			value, err := vm.RunString(fmt.Sprintf(`(()=>{const r=nyanHostExec(%q);return typeof r === "object" && r.success === %t && r.exit_code === %d && r.stdout.trim() === "hello" && r.stderr.trim() === "problem" && Object.keys(r).sort().join(",") === "exit_code,stderr,stdout,success";})()`, command, exitCode == 0, exitCode))
			if err != nil || !value.ToBoolean() {
				t.Fatalf("object access=%v err=%v", value, err)
			}
		})
	}
}

func newArgon2ContractRuntime(t *testing.T) *goja.Runtime {
	return newCommonFileWriterTestVM("")
}

func TestArgon2idCommonVerificationContract(t *testing.T) {
	const saved = "$argon2id$v=19$m=65536,t=3,p=2$MDEyMzQ1Njc4OWFiY2RlZg$8AcZ9tO47h2U7BO3dpzQuEogqm6bqJy8+taXF1/F90g"
	verify := func(t *testing.T, password, encoded string, want bool) {
		t.Helper()
		vm := newArgon2ContractRuntime(t)
		value, err := vm.RunString(fmt.Sprintf(`nyanArgon2idVerify(%q,%q)`, password, encoded))
		if err != nil || value.Export() != want {
			t.Fatalf("verify=%v want=%t err=%v", value, want, err)
		}
	}
	t.Run("saved standard", func(t *testing.T) { verify(t, "fixture-password", saved, true) })
	t.Run("wrong password", func(t *testing.T) { verify(t, "wrong-password", saved, false) })
	for _, tc := range []struct {
		name, password        string
		memory, iterations    uint32
		parallelism           uint8
		saltLength, keyLength int
	}{
		{"higher time", "fixture-password", 65536, 4, 2, 16, 32},
		{"parallelism one", "fixture-password", 65536, 3, 1, 16, 32},
		{"higher memory", "fixture-password", 131072, 3, 2, 16, 32},
		{"minimum digest", "fixture-password", 65536, 3, 2, 16, 16},
		{"long salt and digest", "fixture-password", 65536, 3, 2, 64, 64},
		{"interior sizes", "fixture-password", 65537, 3, 3, 17, 33},
		{"upper limits", "fixture-password", 262144, 10, 16, 64, 64},
		{"4096 bytes", strings.Repeat("x", 4096), 65536, 3, 2, 16, 32},
		{"multibyte password", strings.Repeat("猫", 1365), 65536, 3, 2, 16, 32},
		{"empty verification remains supported", "", 65536, 3, 2, 16, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Generate an independent deterministic fixture with the Argon2 library;
			// generation through the product's API deliberately stays at standard settings.
			salt := bytes.Repeat([]byte("s"), tc.saltLength)
			digest := argon2.IDKey([]byte(tc.password), salt, tc.iterations, tc.memory, tc.parallelism, uint32(tc.keyLength))
			encoded := fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", tc.memory, tc.iterations, tc.parallelism, base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(digest))
			verify(t, tc.password, encoded, true)
		})
	}
	parts := strings.Split(saved, "$")
	changed := func(index int, value string) string {
		p := append([]string(nil), parts...)
		p[index] = value
		return strings.Join(p, "$")
	}
	for _, tc := range []struct{ name, encoded string }{
		{"empty", ""}, {"oversize hash", strings.Repeat("x", 10000)},
		{"prefix", changed(0, "junk")}, {"missing prefix", strings.TrimPrefix(saved, "$")}, {"extra field", saved + "$extra"},
		{"algorithm", changed(1, "argon2i")}, {"version", changed(2, "v=16")}, {"version suffix", changed(2, "v=19x")}, {"version space", changed(2, "v=19 ")}, {"version zero", changed(2, "v=019")},
		{"low memory", changed(3, "m=65535,t=3,p=2")}, {"high memory", changed(3, "m=262145,t=3,p=2")},
		{"low time", changed(3, "m=65536,t=2,p=2")}, {"high time", changed(3, "m=65536,t=11,p=2")},
		{"low parallelism", changed(3, "m=65536,t=3,p=0")}, {"high parallelism", changed(3, "m=65536,t=3,p=17")},
		{"all zero", changed(3, "m=0,t=0,p=0")}, {"overflow", changed(3, "m=4294967296,t=3,p=2")},
		{"narrowing overflow", changed(3, "m=65536,t=3,p=258")}, {"negative", changed(3, "m=-65536,t=3,p=2")},
		{"sign", changed(3, "m=+65536,t=3,p=2")}, {"leading zero", changed(3, "m=065536,t=3,p=2")},
		{"suffix", changed(3, parts[3]+",extra=1")}, {"trailing text", changed(3, parts[3]+"x")}, {"trailing space", changed(3, parts[3]+" ")},
		{"reordered", changed(3, "t=3,m=65536,p=2")}, {"duplicate", changed(3, "m=65536,t=3,t=2")}, {"missing", changed(3, "m=65536,t=3")},
		{"short salt", changed(4, base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0}, 15)))},
		{"long salt", changed(4, base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0}, 65)))},
		{"short digest", changed(5, base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0}, 15)))},
		{"long digest", changed(5, base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0}, 65)))},
		{"invalid salt", changed(4, strings.Repeat("!", 22))}, {"invalid digest", changed(5, strings.Repeat("!", 43))},
		{"padded salt", changed(4, parts[4]+"==")}, {"padded digest", changed(5, parts[5]+"=")},
		{"salt newline", changed(4, parts[4][:5]+"\n"+parts[4][5:])}, {"digest CRLF", changed(5, parts[5][:5]+"\r\n"+parts[5][5:])},
		{"noncanonical salt bits", changed(4, parts[4][:len(parts[4])-1]+"h")},
		{"noncanonical digest bits", changed(5, parts[5][:len(parts[5])-1]+"h")},
		{"URL safe", changed(5, strings.ReplaceAll(parts[5], "+", "-"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseArgon2idHash(tc.encoded); err == nil {
				t.Fatal("invalid hash parsed")
			}
			verify(t, "fixture-password", tc.encoded, false)
		})
	}
	t.Run("overlong password", func(t *testing.T) { verify(t, strings.Repeat("x", 4097), saved, false) })
	t.Run("overlong multibyte password", func(t *testing.T) { verify(t, strings.Repeat("猫", 1366), saved, false) })
	t.Run("generation unchanged", func(t *testing.T) {
		vm := newArgon2ContractRuntime(t)
		value, err := vm.RunString(`const a=nyanArgon2idHash("fixture-password"), b=nyanArgon2idHash("fixture-password");[a,b];`)
		if err != nil {
			t.Fatal(err)
		}
		values := value.Export().([]interface{})
		if values[0] == values[1] {
			t.Fatal("salt reused")
		}
		for _, value := range values {
			encoded := value.(string)
			parsed, err := parseArgon2idHash(encoded)
			if err != nil || parsed.memory != 65536 || parsed.iterations != 3 || parsed.parallelism != 2 || len(parsed.salt) != 16 || len(parsed.digest) != 32 {
				t.Fatalf("generation changed: %s %v", encoded, err)
			}
			verify(t, "fixture-password", encoded, true)
		}
		for _, password := range []string{"", strings.Repeat("x", 4097)} {
			if _, err := vm.RunString(fmt.Sprintf(`nyanArgon2idHash(%q)`, password)); err == nil {
				t.Fatal("invalid password generated")
			}
		}
	})
}

func TestArgon2idCalculationSlots(t *testing.T) {
	const saved = "$argon2id$v=19$m=65536,t=3,p=2$MDEyMzQ1Njc4OWFiY2RlZg$8AcZ9tO47h2U7BO3dpzQuEogqm6bqJy8+taXF1/F90g"
	if cap(oauthArgon2Slots) != 2 {
		t.Fatalf("slots=%d", cap(oauthArgon2Slots))
	}
	for _, operation := range []string{"generate", "verify", "invalid", "overlong"} {
		t.Run(operation, func(t *testing.T) {
			oauthArgon2Slots <- struct{}{}
			oauthArgon2Slots <- struct{}{}
			held := 2
			release := func() {
				for held > 0 {
					<-oauthArgon2Slots
					held--
				}
			}
			defer release()
			started, done := make(chan struct{}), make(chan error, 1)
			go func() {
				vm := newArgon2ContractRuntime(t)
				close(started)
				script := fmt.Sprintf(`nyanArgon2idVerify("fixture-password",%q)`, saved)
				switch operation {
				case "generate":
					script = `nyanArgon2idHash("fixture-password")`
				case "invalid":
					script = `nyanArgon2idVerify("fixture-password","bad")`
				case "overlong":
					script = fmt.Sprintf(`nyanArgon2idVerify(%q,%q)`, strings.Repeat("x", 4097), saved)
				}
				value, err := vm.RunString(script)
				if err == nil && operation != "generate" && value.Export() != (operation == "verify") {
					err = fmt.Errorf("unexpected result: %v", value)
				}
				done <- err
			}()
			<-started
			if operation == "invalid" || operation == "overlong" {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					release()
					<-done
					t.Fatal("invalid input waited for calculation slot")
				}
				return
			}
			select {
			case err := <-done:
				t.Fatalf("calculation bypassed full slots: %v", err)
			case <-time.After(25 * time.Millisecond):
			}
			<-oauthArgon2Slots
			held--
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				release()
				<-done
				t.Fatal("calculation did not finish after releasing a slot")
			}
		})
	}
	if len(oauthArgon2Slots) != 0 {
		t.Fatal("calculation slot leaked")
	}
}

func runPushTargetContract(t *testing.T, scripts map[string]string, params map[string]interface{}) {
	t.Helper()
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	setTestSQLFiles(t, map[string]APIConfig{"group/events": {Script: scripts["main"], ParamCheck: scripts["param"], OutCheck: scripts["out"]}})
	performPush(currentAPISnapshot(), APIConfig{Push: "group/events"}, params)
}

func TestPushTargetAPIContract(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]interface{}
		stop   string
	}{
		{"source", map[string]interface{}{"api": "source", "nested": map[string]interface{}{"value": "kept"}}, ""},
		{"slash source", map[string]interface{}{"api": "/source"}, ""},
		{"forged name", map[string]interface{}{"api": "not-the-target"}, ""},
		{"number api", map[string]interface{}{"api": 7}, ""},
		{"array api", map[string]interface{}{"api": []interface{}{"x", "y"}}, ""},
		{"null api", map[string]interface{}{"api": nil}, ""},
		{"missing api", map[string]interface{}{"value": "kept"}, ""},
		{"nil parameters", nil, ""},
		{"input rejection", map[string]interface{}{"api": "source"}, "param"},
		{"body exception", map[string]interface{}{"api": "source"}, "main"},
		{"output rejection", map[string]interface{}{"api": "source"}, "out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			before, err := json.Marshal(tc.params)
			if err != nil {
				t.Fatal(err)
			}
			scripts := map[string]string{}
			for _, stage := range []string{"param", "main", "out"} {
				path := filepath.Join(dir, stage+".js")
				script := fmt.Sprintf(`if(nyanAllParams.api!=="group/events")throw new Error("wrong Push target");nyanWriteTextFile(%q,nyanAllParams.api);`, filepath.Join(dir, stage+".txt"))
				if stage == tc.stop {
					script += `nyanAllParams.api="changed";nyanAllParams.extra="changed";`
					if stage == "main" {
						script += `throw new Error("expected Push failure");`
					} else {
						script += `({success:false,status:403});`
					}
				} else if stage == "main" {
					script += `"notification";`
				} else {
					script += `({success:true,status:200});`
				}
				if err := os.WriteFile(path, []byte(script), 0600); err != nil {
					t.Fatal(err)
				}
				scripts[stage] = path
			}
			runPushTargetContract(t, scripts, tc.params)
			after, err := json.Marshal(tc.params)
			if err != nil || string(before) != string(after) {
				t.Fatalf("source mutated: before=%s after=%s err=%v", before, after, err)
			}
			for _, stage := range []string{"param", "main", "out"} {
				want := stage == "param" || (stage == "main" && tc.stop != "param") || (stage == "out" && tc.stop != "param" && tc.stop != "main")
				data, err := os.ReadFile(filepath.Join(dir, stage+".txt"))
				if want {
					if err != nil || string(data) != "group/events" {
						t.Fatalf("stage=%s data=%s err=%v", stage, data, err)
					}
				} else if !os.IsNotExist(err) {
					t.Fatalf("unexpected stage %s: %s %v", stage, data, err)
				}
			}
		})
	}
}

func TestPublicPassedOutCheckPreservesTransfer(t *testing.T) {
	for _, checkStatus := range []int{200, 204, 205, 304, 503} {
		for _, kind := range []string{"range", "head", "not_modified"} {
			t.Run(fmt.Sprintf("%s/%d", kind, checkStatus), func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte("abcdef"), 0600); err != nil {
					t.Fatal(err)
				}
				out := fmt.Sprintf(`({success:true,status:%d,result:"must not replace file"});`, checkStatus)
				resetJavascriptInclude(t)
				setTestSQLFiles(t, map[string]APIConfig{"assets": {Type: apiTypePublic, Path: dir, OutCheck: writeTestScript(t, out)}})
				handler := http.HandlerFunc(unifiedHandler)
				method := http.MethodGet
				if kind == "head" {
					method = http.MethodHead
				}
				req := httptest.NewRequest(method, "/assets/data.txt", nil)
				wantStatus, wantBody := http.StatusOK, ""
				switch kind {
				case "range":
					req.Header.Set("Range", "bytes=1-3")
					wantStatus, wantBody = http.StatusPartialContent, "bcd"
				case "not_modified":
					req.Header.Set("If-Modified-Since", time.Now().UTC().Add(time.Hour).Format(http.TimeFormat))
					wantStatus = http.StatusNotModified
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != wantStatus || rec.Body.String() != wantBody {
					t.Fatalf("transfer changed: HTTP=%d body=%q want=%d/%q", rec.Code, rec.Body.String(), wantStatus, wantBody)
				}
				if kind == "range" && rec.Header().Get("Content-Range") != "bytes 1-3/6" {
					t.Fatalf("range header lost: %v", rec.Header())
				}
			})
		}
	}
}

func TestJSONRPCShipmentCheckPreservesEnvelope(t *testing.T) {
	for _, stage := range []string{"out_allow", "out_deny", "check_only"} {
		for _, status := range []int{200, 201, 204, 205, 304, 403} {
			t.Run(fmt.Sprintf("%s/%d", stage, status), func(t *testing.T) {
				param := `({success:true,status:200,result:"checked"});`
				out := fmt.Sprintf(`({success:%t,status:%d,result:"checked"});`, stage != "out_deny", status)
				params := `{}`
				if stage == "check_only" {
					param = out
					params = `{"nyan_mode":"checkOnly"}`
				}
				resetJavascriptInclude(t)
				setTestSQLiteDB(t)
				setTestSQLFiles(t, map[string]APIConfig{"target": {Script: writeTestScript(t, `({status:201,value:"original"});`), ParamCheck: writeTestScript(t, param), OutCheck: writeTestScript(t, out)}})
				handler := http.HandlerFunc(handleJSONRPC)
				server := httptest.NewServer(handler)
				defer server.Close()
				resp, err := server.Client().Post(server.URL+"/nyan-rpc", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":"shipment","method":"target","params":`+params+`}`))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				wantStatus := 201
				if stage != "out_allow" {
					wantStatus = status
					if status == 204 || status == 205 || status == 304 {
						wantStatus = 200
					}
				}

				if resp.StatusCode != wantStatus {
					t.Errorf("HTTP=%d want=%d", resp.StatusCode, wantStatus)
				}
				var envelope map[string]interface{}
				if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
					t.Fatalf("JSON-RPC envelope lost: %v", err)
				}
				if envelope["jsonrpc"] != "2.0" || envelope["id"] != "shipment" {
					t.Fatalf("envelope changed: %v", envelope)
				}
				var result map[string]interface{}
				result, _ = envelope["result"].(map[string]interface{})
				if envelope["error"] != nil {
					t.Fatalf("unexpected RPC error: %v", envelope)
				}
				if stage == "out_allow" {
					if result["value"] != "original" {
						t.Fatalf("API result lost: %v", envelope)
					}
				} else if result["status"] != float64(status) || result["success"] != (stage != "out_deny") || result["result"] != "checked" {
					t.Fatalf("check result changed: %v", envelope)
				}
			})
		}
	}
}

func TestExecutionModeReferencedSchema(t *testing.T) {
	const input = `{"$anchor":"InputAnchor","type":"object","properties":{"value":{"type":"string"},"child":{"$anchor":"ChildAnchor","$ref":"#/$defs/Input"},"embedded":{"$id":"urn:nyanql:embedded-input","type":"object","properties":{"flag":{"type":"boolean"}},"additionalProperties":false}},"required":["value"],"additionalProperties":false}`
	for _, rootRef := range []string{"#/$defs/Input", "#/$defs/Alias", "#/$defs/Input~1escaped~0name", "#InputAnchor"} {
		t.Run(rootRef, func(t *testing.T) {
			var original map[string]interface{}
			raw := fmt.Sprintf(`{"$id":"urn:nyanql:root-input","type":"object","$ref":%q,"$defs":{"Input":%s,"Alias":{"$ref":"#/$defs/Input"},"Input/escaped~name":%s,"nyan_input":{"const":"reserved"}}}`, rootRef, input, strings.NewReplacer(`"$anchor":"InputAnchor",`, "", `"$anchor":"ChildAnchor",`, "", `"$id":"urn:nyanql:embedded-input",`, "").Replace(input))
			if err := json.Unmarshal([]byte(raw), &original); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(original)
			normalized := normalizedMCPInputSchema(original)
			after, _ := json.Marshal(original)
			if !bytes.Equal(before, after) {
				t.Fatal("normalization mutated original schema")
			}
			if twice := normalizedMCPInputSchema(normalized); !reflect.DeepEqual(twice, normalized) {
				t.Fatal("repeated normalization changed schema")
			}
			// tools/list consumers compile the schema under their own URI.
			clientCompiler := jsonschema.NewCompiler()
			clientCompiler.UseLoader(rejectingJSONSchemaLoader{})
			const clientLocation = "https://client.example/tool-input"
			if err := clientCompiler.AddResource(clientLocation, normalized); err != nil {
				t.Fatal(err)
			}
			if _, err := clientCompiler.Compile(clientLocation); err != nil {
				t.Fatalf("published schema is not self-contained: %v", err)
			}
			for _, tc := range []struct {
				name, args string
				invalid    bool
			}{
				{"omitted", `{"value":"ok"}`, false},
				{"check_only", `{"value":"ok","nyan_mode":"checkOnly"}`, false},
				{"normal", `{"value":"ok","nyan_mode":""}`, false},
				{"required", `{"nyan_mode":"checkOnly"}`, true},
				{"type", `{"value":1,"nyan_mode":"checkOnly"}`, true},
				{"extra", `{"value":"ok","extra":1,"nyan_mode":"checkOnly"}`, true},
				{"bad_mode", `{"value":"ok","nyan_mode":"bad"}`, true},
				{"null_mode", `{"value":"ok","nyan_mode":null}`, true},
				{"nested", `{"value":"ok","nyan_mode":"checkOnly","child":{"value":"child"}}`, false},
				{"nested_mode_stays_forbidden", `{"value":"ok","child":{"value":"child","nyan_mode":"checkOnly"}}`, true},
				{"nested_required", `{"value":"ok","nyan_mode":"checkOnly","child":{}}`, true},
				{"embedded_resource", `{"value":"ok","nyan_mode":"checkOnly","embedded":{"flag":true}}`, false},
				{"embedded_extra", `{"value":"ok","nyan_mode":"checkOnly","embedded":{"flag":true,"extra":1}}`, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var args interface{}
					if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
						t.Fatal(err)
					}
					if err := validateJSONSchemaValue(normalized, args); (err != nil) != tc.invalid {
						t.Fatalf("validation=%v want invalid=%t", err, tc.invalid)
					}
				})
			}
		})
	}
}

func TestExecutionModeDynamicAnchor(t *testing.T) {
	for _, ref := range []string{"#/$defs/Input", "#Input"} {
		t.Run(ref, func(t *testing.T) {
			var original map[string]interface{}
			raw := fmt.Sprintf(`{"type":"object","$ref":%q,"$defs":{"Input":{"$dynamicAnchor":"Input","type":"object","properties":{"value":{"type":"string"},"child":{"$dynamicRef":"#Input"}},"required":["value"],"additionalProperties":false}}}`, ref)
			if err := json.Unmarshal([]byte(raw), &original); err != nil {
				t.Fatal(err)
			}
			if _, err := compileJSONSchema(original); err != nil {
				t.Fatalf("original schema: %v", err)
			}
			before, _ := json.Marshal(original)
			normalized := normalizedMCPInputSchema(original)
			compiled, err := compileJSONSchema(normalized)
			if err != nil {
				t.Fatalf("normalized schema: %v", err)
			}
			after, _ := json.Marshal(original)
			if !bytes.Equal(before, after) {
				t.Fatal("normalization mutated original schema")
			}
			definitions := normalized["$defs"].(map[string]interface{})
			if definitions["Input"].(map[string]interface{})["$dynamicAnchor"] != "Input" {
				t.Fatal("original dynamic anchor was removed")
			}
			if twice := normalizedMCPInputSchema(normalized); !reflect.DeepEqual(twice, normalized) {
				t.Fatal("repeated normalization changed schema")
			}
			for _, tc := range []struct {
				name, args string
				invalid    bool
			}{
				{"omitted", `{"value":"ok"}`, false},
				{"normal", `{"value":"ok","nyan_mode":""}`, false},
				{"check_only", `{"value":"ok","nyan_mode":"checkOnly"}`, false},
				{"missing_required", `{"nyan_mode":"checkOnly"}`, true},
				{"bad_mode", `{"value":"ok","nyan_mode":"CHECKONLY"}`, true},
				{"extra", `{"value":"ok","nyan_mode":"checkOnly","extra":true}`, true},
				{"recursive", `{"value":"ok","nyan_mode":"checkOnly","child":{"value":"child","child":{"value":"grandchild"}}}`, false},
				{"recursive_required", `{"value":"ok","child":{"value":"child","child":{}}}`, true},
				{"recursive_type", `{"value":"ok","child":{"value":42}}`, true},
				{"recursive_extra", `{"value":"ok","child":{"value":"child","extra":true}}`, true},
				{"recursive_mode_stays_forbidden", `{"value":"ok","child":{"value":"child","nyan_mode":"checkOnly"}}`, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var args interface{}
					if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
						t.Fatal(err)
					}
					if err := compiled.Validate(args); (err != nil) != tc.invalid {
						t.Fatalf("validation=%v want invalid=%t", err, tc.invalid)
					}
				})
			}
		})
	}
}

func TestReceiveLimitsConfiguration(t *testing.T) {
	for _, tc := range []struct {
		input    string
		http, ws int64
		bad      bool
	}{
		{`{}`, 20 << 20, 20 << 20, false},
		{`{"receiveLimits":{}}`, 20 << 20, 20 << 20, false},
		{`{"receiveLimits":{"httpBodyBytes":0,"webSocketMessageBytes":0}}`, 20 << 20, 20 << 20, false},
		{`{"receiveLimits":{"httpBodyBytes":32,"webSocketMessageBytes":64}}`, 32, 64, false},
		{`{"receiveLimits":{"httpBodyBytes":-1}}`, 0, 0, true},
		{`{"receiveLimits":{"webSocketMessageBytes":-1}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":1.5}}`, 0, 0, true},

		{`{"receiveLimits":{"httpBodyBytes":"20MB","webSocketMessageBytes":"1GB"}}`, 20 << 20, 1 << 30, false},
		{`{"receiveLimits":{"httpBodyBytes":"2MB","webSocketMessageBytes":64}}`, 2 << 20, 64, false},
		{`{"receiveLimits":{"httpBodyBytes":" 2 mb ","webSocketMessageBytes":"1GiB"}}`, 2 << 20, 1 << 30, false},
		{`{"receiveLimits":{"httpBodyBytes":"2KB","webSocketMessageBytes":"3KiB"}}`, 2 << 10, 3 << 10, false},
		{`{"receiveLimits":{"httpBodyBytes":"4B","webSocketMessageBytes":"5"}}`, 4, 5, false},
		{`{"receiveLimits":{"httpBodyBytes":"0MB","webSocketMessageBytes":"0"}}`, 20 << 20, 20 << 20, false},
		{`{"receiveLimits":{"httpBodyBytes":"9223372036854775807B"}}`, 9223372036854775807, 20 << 20, false},
		{`{"receiveLimits":{"httpBodyBytes":"8589934591GB"}}`, 8589934591 << 30, 20 << 20, false},
		{`{"receiveLimits":{"httpBodyBytes":"8589934592GB"}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":"9223372036854775808B"}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":"-1MB"}}`, 0, 0, true},
		{`{"receiveLimits":{"webSocketMessageBytes":"1.5MB"}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":""}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":"MB"}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":"2XB"}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":"2MBjunk"}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":true}}`, 0, 0, true},
		{`{"receiveLimits":{"httpBodyBytes":9223372036854775808}}`, 0, 0, true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var cfg Config
			err := json.Unmarshal([]byte(tc.input), &cfg)
			if tc.bad {
				if err == nil {
					t.Fatal("invalid limit accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ReceiveLimits.httpBodyBytes() != tc.http || cfg.ReceiveLimits.webSocketMessageBytes() != tc.ws {
				t.Fatalf("wrong effective limits: %+v", cfg.ReceiveLimits)
			}
		})
	}
}

func TestReceiveLimitsHTTP(t *testing.T) {
	old := config.ReceiveLimits
	t.Cleanup(func() { config.ReceiveLimits = old })
	for _, tc := range []struct {
		name    string
		limit   int64
		size    int
		unknown bool
		status  int
	}{
		{"below", 64, 63, false, 200}, {"exact", 64, 64, false, 200}, {"over", 64, 65, false, 413},
		{"stream exact", 64, 64, true, 200}, {"stream over", 64, 65, true, 413},
		{"raised", 128, 100, true, 200},
		{"default exact", 0, 20 << 20, true, 200}, {"default over", 0, (20 << 20) + 1, true, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.ReceiveLimits.HTTPBodyBytes = tc.limit
			called := false
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				data, err := io.ReadAll(r.Body)
				if err != nil || len(data) != tc.size {
					t.Errorf("body changed: len=%d err=%v", len(data), err)
				}
				w.WriteHeader(200)
			})
			handler := receiveTestHTTPHandler(next)
			req := httptest.NewRequest("POST", "/nyan-rpc", strings.NewReader(strings.Repeat("x", tc.size)))
			if tc.unknown {
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status || called != (tc.status == 200) {
				t.Fatalf("status=%d called=%v", rec.Code, called)
			}
		})
	}
	// Form parsing must respect a configured limit greater than net/http's 10 MiB default.
	config.ReceiveLimits.HTTPBodyBytes = 12 << 20
	req := httptest.NewRequest("POST", "/", strings.NewReader("value="+strings.Repeat("a", 11<<20)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	receiveTestHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if len(r.PostForm.Get("value")) != 11<<20 {
			t.Error("form truncated")
		}
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

func TestReceiveLimitsWebSocket(t *testing.T) {
	old := config.ReceiveLimits
	t.Cleanup(func() { config.ReceiveLimits = old })
	setTestSQLFiles(t, map[string]APIConfig{"channel": {}})
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })
	server := httptest.NewServer(receiveLimitHandler(http.HandlerFunc(unifiedHandler)))
	defer server.Close()
	config.ReceiveLimits.WebSocketMessageBytes = 64
	for _, size := range []int{63, 64, 65} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			dialer := websocket.Dialer{WriteBufferSize: 16, HandshakeTimeout: 3 * time.Second}
			conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/channel", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			message := `{"api":"x","pad":"` + strings.Repeat("x", size-20) + `"}`
			if len(message) != size {
				t.Fatal("bad test message length")
			}
			writer, err := conn.NextWriter(websocket.TextMessage)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = writer.Write([]byte(message)); err != nil {
				t.Fatal(err)
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			_, _, err = conn.ReadMessage()
			if size > 64 {
				if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
					t.Fatalf("expected close 1009, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func receiveTestHTTPHandler(next http.Handler) http.Handler { return receiveLimitHandler(next) }

func TestReceiveLimitsLargeFormCollection(t *testing.T) {
	old := config.ReceiveLimits
	t.Cleanup(func() { config.ReceiveLimits = old })
	config.ReceiveLimits.HTTPBodyBytes = 12 << 20
	req := httptest.NewRequest("POST", "/", strings.NewReader("value="+strings.Repeat("a", 11<<20)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	if !enforceReceiveBodyLimit(rec, req) {
		t.Fatalf("status %d", rec.Code)
	}
	params, err := collectRequestParams(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(params["value"].(string)) != 11<<20 {
		t.Fatal("form truncated")
	}
}

func TestReceiveLimitsWSClient(t *testing.T) {
	old := config.ReceiveLimits
	t.Cleanup(func() { config.ReceiveLimits = old })
	config.ReceiveLimits.WebSocketMessageBytes = 32
	closed := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err = conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", 33))); err != nil {
			closed <- err
			return
		}
		_, _, err = conn.ReadMessage()
		closed <- err
	}))
	defer server.Close()
	cfg := wsClientConfig{name: "limit-test", connectURL: "ws" + strings.TrimPrefix(server.URL, "http")}
	runtime := newWSClientRuntime(cfg)
	err := runtime.connectAndListen(cfg)
	if !errors.Is(err, websocket.ErrReadLimit) {
		t.Fatalf("expected receive limit error, got %v", err)
	}
	select {
	case err := <-closed:
		if !websocket.IsCloseError(err, 1009) {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missing close")
	}
}

func TestHTTPTimeoutConfiguration(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  [4]time.Duration
		bad   bool
	}{
		{`{}`, [4]time.Duration{30 * time.Second, 20 * time.Minute, 30 * time.Minute, 5 * time.Minute}, false},
		{`{"httpTimeouts":{}}`, [4]time.Duration{30 * time.Second, 20 * time.Minute, 30 * time.Minute, 5 * time.Minute}, false},
		{`{"httpTimeouts":{"readTimeout":"0s","writeTimeout":null}}`, [4]time.Duration{30 * time.Second, 20 * time.Minute, 30 * time.Minute, 5 * time.Minute}, false},
		{`{"httpTimeouts":{"readHeaderTimeout":"1s","readTimeout":"2m","writeTimeout":"1h","idleTimeout":"500ms"}}`, [4]time.Duration{time.Second, 2 * time.Minute, time.Hour, 500 * time.Millisecond}, false},
		{`{"httpTimeouts":{"readTimeout":"-1s"}}`, [4]time.Duration{}, true},
		{`{"httpTimeouts":{"readTimeout":""}}`, [4]time.Duration{}, true},
		{`{"httpTimeouts":{"readTimeout":20}}`, [4]time.Duration{}, true},
		{`{"httpTimeouts":{"writeTimeout":"30"}}`, [4]time.Duration{}, true},
		{`{"httpTimeouts":{"idleTimeout":"999999999999999999h"}}`, [4]time.Duration{}, true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var cfg Config
			err := json.Unmarshal([]byte(tc.input), &cfg)
			if tc.bad {
				if err == nil {
					t.Fatal("invalid timeout accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			server := newConfiguredHTTPServer("", nil, cfg.HTTPTimeouts)
			got := [4]time.Duration{server.ReadHeaderTimeout, server.ReadTimeout, server.WriteTimeout, server.IdleTimeout}
			if got != tc.want {
				t.Fatalf("timeouts=%v want=%v", got, tc.want)
			}
			encoded, err := json.Marshal(cfg.HTTPTimeouts)
			if err != nil {
				t.Fatal(err)
			}
			var roundtrip HTTPTimeoutsConfig
			if err = json.Unmarshal(encoded, &roundtrip); err != nil {
				t.Fatal(err)
			}
			if roundtrip != cfg.HTTPTimeouts {
				t.Fatal("roundtrip changed timeouts")
			}
		})
	}
}

func TestHTTPTimeoutSlowRequests(t *testing.T) {
	for _, stage := range []string{"header", "body", "idle"} {
		t.Run(stage, func(t *testing.T) {
			var deadlines HTTPTimeoutsConfig
			if err := json.Unmarshal([]byte(`{"readHeaderTimeout":"150ms","readTimeout":"150ms","writeTimeout":"2s","idleTimeout":"150ms"}`), &deadlines); err != nil {
				t.Fatal(err)
			}
			handled := make(chan struct{}, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !enforceReceiveBodyLimit(w, r) {
					return
				}
				handled <- struct{}{}
				w.Header().Set("Content-Length", "2")
				_, _ = w.Write([]byte("ok"))
			})
			server := httptest.NewUnstartedServer(handler)
			server.Config = newConfiguredHTTPServer("", handler, deadlines)
			server.Start()
			defer server.Close()
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			switch stage {
			case "header":
				_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: test\r\nX-Pending: ")
			case "body":
				_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 10\r\n\r\nx")
			case "idle":
				_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: test\r\n\r\n")
			}
			if err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			if stage == "idle" {
				response, err := http.ReadResponse(reader, nil)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(response.Body)
				response.Body.Close()
				if err != nil || string(body) != "ok" {
					t.Fatalf("healthy request failed: %s %v", body, err)
				}
			}
			// The server must finish/close the slow connection before the client deadline.
			_, err = io.ReadAll(reader)
			if e, ok := err.(net.Error); ok && e.Timeout() {
				t.Fatal("server failed to enforce deadline")
			}
			if stage != "idle" {
				select {
				case <-handled:
					t.Fatal("incomplete request reached handler body")
				default:
				}
			}
		})
	}
}

func TestHTTPTimeoutWrite(t *testing.T) {
	var deadlines HTTPTimeoutsConfig
	if err := json.Unmarshal([]byte(`{"writeTimeout":"100ms"}`), &deadlines); err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		_, _ = w.Write([]byte("too late"))
	})
	server := httptest.NewUnstartedServer(handler)
	server.Config = newConfiguredHTTPServer("", handler, deadlines)
	server.Start()
	defer server.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(server.URL)
	if response != nil {
		defer response.Body.Close()
	}
	if err == nil {
		t.Fatal("expired write deadline allowed a response")
	}
}

func TestHTTPTimeoutWebSocketStaysOpen(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{"channel": {}})
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })
	handler := receiveLimitHandler(http.HandlerFunc(unifiedHandler))
	var deadlines HTTPTimeoutsConfig
	if err := json.Unmarshal([]byte(`{"readTimeout":"100ms","writeTimeout":"100ms","idleTimeout":"100ms"}`), &deadlines); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config = newConfiguredHTTPServer("", handler, deadlines)
	server.Start()
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/channel", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(250 * time.Millisecond)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err = conn.WriteMessage(websocket.TextMessage, []byte(`{"api":"missing"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err = conn.ReadMessage(); err != nil {
		t.Fatalf("HTTP deadline leaked into WebSocket: %v", err)
	}
}

type admissionBodyProbe struct {
	reader        io.Reader
	reads, closed int
}

func (body *admissionBodyProbe) Read(p []byte) (int, error) {
	n, err := body.reader.Read(p)
	body.reads += n
	return n, err
}
func (body *admissionBodyProbe) Close() error { body.closed++; return nil }

func TestReceiveAdmissionBusyAndRateDoNotRead(t *testing.T) {
	for _, mode := range []string{"busy", "rate", "origin"} {
		t.Run(mode, func(t *testing.T) {
			handler, name := newReceiveAdmissionHandler(t, mode == "rate")
			if mode == "busy" {
				release, ok := acquireMCPExecutionSlot(name, 1)
				if !ok {
					t.Fatal("slot unavailable")
				}
				defer release()
			}
			makeRequest := func() *http.Request {
				req := httptest.NewRequest("POST", "https://service.example/"+name, nil)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				req.Header.Set("Origin", "https://client.example")
				req.ContentLength = 1 << 20
				req.Body = &admissionBodyProbe{reader: strings.NewReader(strings.Repeat("x", 1<<20))}
				return req
			}
			if mode == "rate" {
				handler.ServeHTTP(httptest.NewRecorder(), makeRequest())
			}
			req := makeRequest()
			want := 503
			if mode == "rate" {
				want = 429
			}
			if mode == "origin" {
				want = 403
				req.Header.Set("Origin", "https://untrusted.example")
			}
			probe := req.Body.(*admissionBodyProbe)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != want || probe.reads != 0 || probe.closed != 0 {
				t.Fatalf("status=%d read=%d close=%d", rec.Code, probe.reads, probe.closed)
			}
		})
	}
}

func TestReceiveAdmissionCORS(t *testing.T) {
	handler, name := newReceiveAdmissionHandler(t, false)
	for _, path := range []string{"/ordinary", "/nyan-rpc", "/" + name} {
		for _, unknown := range []bool{false, true} {
			req := httptest.NewRequest("POST", "https://service.example"+path, strings.NewReader(strings.Repeat("x", 65)))
			req.SetBasicAuth("audit", "audit")
			req.Header.Set("Origin", "https://client.example")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if unknown {
				req.ContentLength = -1
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			origin := rec.Header().Get("Access-Control-Allow-Origin")
			if rec.Code != 413 || (origin != "*" && origin != "https://client.example") {
				t.Fatalf("%s unknown=%v status=%d CORS=%q", path, unknown, rec.Code, origin)
			}
		}
	}
}

func TestReceiveAdmissionOverflowDoesNotCloseBody(t *testing.T) {
	handler, name := newReceiveAdmissionHandler(t, false)
	for _, path := range []string{"/ordinary", "/" + name} {
		probe := &admissionBodyProbe{reader: strings.NewReader(strings.Repeat("x", 65))}
		req := httptest.NewRequest("POST", "https://service.example"+path, nil)
		req.Body = probe
		req.ContentLength = -1
		req.SetBasicAuth("audit", "audit")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != 413 || probe.closed != 0 {
			t.Fatalf("%s status=%d close=%d", path, rec.Code, probe.closed)
		}
	}
}

func TestReceiveAdmissionChunkedStopsAtLimit(t *testing.T) {
	handler, name := newReceiveAdmissionHandler(t, false)
	server := httptest.NewServer(handler)
	defer server.Close()
	for _, path := range []string{"/ordinary", "/" + name} {
		func() {
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			// No terminal chunk: the sender stops immediately after exceeding 64 bytes.
			_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: service.example\r\nAuthorization: Basic YXVkaXQ6YXVkaXQ=\r\nOrigin: https://client.example\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n41\r\n%s\r\n", path, strings.Repeat("x", 65))
			if err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			response, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatalf("%s waited for unread body: %v", path, err)
			}
			defer response.Body.Close()
			if _, err := io.ReadAll(response.Body); err != nil {
				t.Fatalf("413 response body stalled: %v", err)
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("connection remains after 413; want EOF, got %v", err)
			}
			if response.StatusCode != 413 || response.Header.Get("Access-Control-Allow-Origin") == "" {
				t.Fatalf("%s response=%v", path, response)
			}
		}()
	}
}

func newReceiveAdmissionHandler(t *testing.T, rate bool) (http.Handler, string) {
	t.Helper()
	old := config
	t.Cleanup(func() { config = old })
	config.BasicAuth = BasicAuthConfig{Username: "audit", Password: "audit"}
	config.ReceiveLimits.HTTPBodyBytes = 64
	name := strings.ReplaceAll(t.Name(), "/", "-")
	mcp := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", AllowedOrigins: []string{"https://client.example"}, MaxConcurrent: 1}
	if rate {
		mcp.RateLimit = &HTTPRateLimitConfig{Requests: 1, Window: "1m"}
	}
	setTestSQLFiles(t, map[string]APIConfig{name: mcp})
	return newServiceHTTPHandler(), name
}
func TestReceiveAdmissionBasicAuthBeforeBody(t *testing.T) {
	handler, _ := newReceiveAdmissionHandler(t, false)
	for _, path := range []string{"/ordinary", "/nyan-rpc", "/nyan/detail"} {
		req := httptest.NewRequest("POST", path, nil)
		probe := &admissionBodyProbe{reader: strings.NewReader(strings.Repeat("x", 1<<20))}
		req.Body = probe
		req.ContentLength = 1 << 20
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != 401 || probe.reads != 0 || probe.closed != 0 {
			t.Fatalf("%s status=%d reads=%d closed=%d", path, rec.Code, probe.reads, probe.closed)
		}
	}
}

func TestReceiveAdmissionOAuthBusyDoesNotRead(t *testing.T) {
	_, name := newReceiveAdmissionHandler(t, false)
	release, ok := acquireMCPExecutionSlot(name+":oauth:oauthToken", 1)
	if !ok {
		t.Fatal("slot unavailable")
	}
	defer release()
	req := httptest.NewRequest("POST", "https://service.example/token", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	probe := &admissionBodyProbe{reader: strings.NewReader(strings.Repeat("x", 1024))}
	req.Body = probe
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", MaxConcurrent: 1, OAuth: MCPOAuthConfig{Token: "token"}}
	handleMCPOAuthHTTPRequest(nil, rec, req, name, server, "token", "oauthToken")
	if rec.Code != 503 || probe.reads != 0 || probe.closed != 0 {
		t.Fatalf("status=%d reads=%d closed=%d", rec.Code, probe.reads, probe.closed)
	}
}

// Inspect the request at the upgrade boundary: keeping the buffered Body here
// retains the allocation for the lifetime of the WebSocket handler.
func TestReceiveLimitsWebSocketReleasesHandshakeBody(t *testing.T) {
	setTestSQLFiles(t, map[string]APIConfig{"channel": {}})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handleWebSocketWithSnapshot(currentAPISnapshot(), w, r) })
	oldCheck := upgrader.CheckOrigin
	t.Cleanup(func() { upgrader.CheckOrigin = oldCheck })
	reachedUpgrade := false
	upgrader.CheckOrigin = func(r *http.Request) bool {
		reachedUpgrade = true
		if r.Body != http.NoBody {
			t.Error("buffered HTTP body remains referenced at WebSocket upgrade")
		}
		return false // Stop before hijacking; no socket or GC timing is needed.
	}
	req := httptest.NewRequest("GET", "http://service.example/", strings.NewReader(strings.Repeat("x", 16<<20)))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !reachedUpgrade {
		t.Fatalf("upgrade not reached: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestReceiveAdmissionBusyRespondsWithoutBody(t *testing.T) {
	handler, name := newReceiveAdmissionHandler(t, false)
	release, ok := acquireMCPExecutionSlot(name, 1)
	if !ok {
		t.Fatal("slot unavailable")
	}
	defer release()
	assertEarlyBusyResponse(t, handler, "/"+name, "application/json")
}

func assertEarlyBusyResponse(t *testing.T, handler http.Handler, path, contentType string) {
	t.Helper()
	assertEarlyRejectionEOF(t, handler, path, contentType, http.StatusServiceUnavailable)
}

func assertEarlyRejectionEOF(t *testing.T, handler http.Handler, path, contentType string, status int) {
	t.Helper()
	for _, framing := range []string{"Content-Length: 32", "Transfer-Encoding: chunked"} {
		t.Run(framing, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()
			conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: service.example\r\nContent-Type: %s\r\nAccept: application/json, text/event-stream\r\n%s\r\n\r\n", path, contentType, framing)
			if err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			response, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatalf("early rejection waited for body: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != status || !response.Close {
				t.Fatalf("status=%d close=%v", response.StatusCode, response.Close)
			}
			if _, err := io.ReadAll(response.Body); err != nil {
				t.Fatalf("response body stalled: %v", err)
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("connection remains after rejection; want EOF, got %v", err)
			}
		})
	}
}

func TestReceiveAdmissionOAuthBusyRespondsWithoutBody(t *testing.T) {
	_, name := newReceiveAdmissionHandler(t, false)
	release, ok := acquireMCPExecutionSlot(name+":oauth:oauthToken", 1)
	if !ok {
		t.Fatal("slot unavailable")
	}
	defer release()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", MaxConcurrent: 1, OAuth: MCPOAuthConfig{Token: "token"}}
		handleMCPOAuthHTTPRequest(nil, w, r, name, server, "token", "oauthToken")
	})
	assertEarlyBusyResponse(t, handler, "/token", "application/x-www-form-urlencoded")
}

func TestExecutionModeDraftIdentifierReferences(t *testing.T) {
	for _, tc := range []struct {
		name, draft, identifier string
		preserve                bool
	}{
		{"draft4_anchor", "http://json-schema.org/draft-04/schema#", `"id":"#Input",`, true},
		{"draft4_resource", "http://json-schema.org/draft-04/schema#", `"id":"urn:test:input",`, true},
		{"draft7_anchor", "http://json-schema.org/draft-07/schema#", `"$id":"#Input",`, true},
		{"modern_id_annotation", "https://json-schema.org/draft/2020-12/schema", `"id":"#Input",`, false},
		{"draft4_data_id", "http://json-schema.org/draft-04/schema#", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var original map[string]interface{}
			raw := fmt.Sprintf(`{"$schema":%q,"$ref":"#/definitions/Input","definitions":{"Input":{%s"type":"object","properties":{"id":{"type":"integer"}},"required":["id"],"additionalProperties":false}}}`, tc.draft, tc.identifier)
			if err := json.Unmarshal([]byte(raw), &original); err != nil {
				t.Fatal(err)
			}
			if _, err := compileJSONSchema(original); err != nil {
				t.Fatalf("original: %v", err)
			}
			before, _ := json.Marshal(original)
			normalized := normalizedMCPInputSchema(original)
			compiled, err := compileJSONSchema(normalized)
			if err != nil {
				t.Fatalf("normalized: %v", err)
			}
			after, _ := json.Marshal(original)
			if !bytes.Equal(before, after) {
				t.Fatal("original mutated")
			}
			if !reflect.DeepEqual(normalized, normalizedMCPInputSchema(normalized)) {
				t.Fatal("normalization is not idempotent")
			}
			if tc.preserve && normalized["$ref"] != original["$ref"] {
				t.Fatal("identified resource was copied")
			}
			if err := compiled.Validate(map[string]interface{}{"id": 123}); err != nil {
				t.Fatalf("valid input rejected: %v", err)
			}
			if err := compiled.Validate(map[string]interface{}{"id": "wrong"}); err == nil {
				t.Fatal("invalid id accepted")
			}
			if err := compiled.Validate(map[string]interface{}{}); err == nil {
				t.Fatal("required id ignored")
			}
			err = compiled.Validate(map[string]interface{}{"id": 123, "nyan_mode": "checkOnly"})
			if (err != nil) != tc.preserve {
				t.Fatalf("mode extension changed: %v", err)
			}
		})
	}
}

func TestReceiveAdmissionRateRejectionClosesConnection(t *testing.T) {
	handler, name := newReceiveAdmissionHandler(t, true)
	seed := httptest.NewRequest("POST", "http://service.example/"+name, nil)
	seed.RemoteAddr = "127.0.0.1:1"
	seed.Header.Set("Content-Type", "application/json")
	seed.Header.Set("Accept", "application/json, text/event-stream")
	handler.ServeHTTP(httptest.NewRecorder(), seed)
	assertEarlyRejectionEOF(t, handler, "/"+name, "application/json", http.StatusTooManyRequests)
}

func TestReceiveAdmissionEarlyRejectionEOF(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, headers string
		status                      int
	}{
		{"origin", "POST", "mcp", "Origin: https://untrusted.example\r\n", 403},
		{"method", "PUT", "mcp", "", 405},
		{"content_type", "POST", "mcp", "Content-Type: text/plain\r\n", 415},
		{"accept", "POST", "mcp", "Accept: text/plain\r\n", 406},
		{"options", "OPTIONS", "mcp", "", 204},
		{"cors_preflight", "OPTIONS", "/ordinary", "Origin: https://client.example\r\nAccess-Control-Request-Method: POST\r\n", 204},
		{"basic_auth", "POST", "/ordinary", "", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, name := newReceiveAdmissionHandler(t, false)
			path := tc.path
			if path == "mcp" {
				path = "/" + name
			}
			assertUnreadBodyRejectionEOF(t, handler, tc.method, path, tc.headers, tc.status)
		})
	}
}

func assertUnreadBodyRejectionEOF(t *testing.T, handler http.Handler, method, path, headers string, status int) {
	t.Helper()
	for _, framing := range []string{"Content-Length: 32", "Transfer-Encoding: chunked"} {
		t.Run(framing, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			requestHeaders := headers
			if !strings.Contains(headers, "Content-Type:") {
				requestHeaders += "Content-Type: application/json\r\n"
			}
			if !strings.Contains(headers, "Accept:") {
				requestHeaders += "Accept: application/json, text/event-stream\r\n"
			}
			_, err = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: service.example\r\n%s%s\r\n\r\n", method, path, requestHeaders, framing)
			if err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			response, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatalf("expected immediate %d; blocked on missing body: %v", status, err)
			}
			defer response.Body.Close()
			if response.StatusCode != status {
				t.Fatalf("status=%d want=%d", response.StatusCode, status)
			}
			if !response.Close {
				t.Fatal("rejected body connection remains reusable")
			}
			if _, err := io.ReadAll(response.Body); err != nil {
				t.Fatal(err)
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("expected EOF after rejection: %v", err)
			}
		})
	}
}

func TestReceiveAdmissionOAuthEarlyRejectionEOF(t *testing.T) {
	for _, tc := range []struct {
		name, method, role, headers string
		status                      int
	}{
		{"origin", "POST", "oauthToken", "Origin: https://untrusted.example\r\n", 403},
		{"method", "POST", "authorizationServerMetadata", "", 405},
		{"options", "OPTIONS", "oauthToken", "", 204},
		{"content_type", "POST", "oauthToken", "Content-Type: text/plain\r\n", 415},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, name := newReceiveAdmissionHandler(t, false)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", AllowedOrigins: []string{"https://client.example"}}
				handleMCPOAuthHTTPRequest(nil, w, r, name, server, "oauth", tc.role)
			})
			assertUnreadBodyRejectionEOF(t, handler, tc.method, "/oauth", tc.headers, tc.status)
		})
	}
}

func TestReceiveAdmissionMuxEarlyResponsesEOF(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, headers string
		status                      int
	}{
		{"preflight_without_origin", "OPTIONS", "/ordinary", "Access-Control-Request-Method: POST\r\n", 204},
		{"slash_redirect", "GET", "/nyan", "", 301},
		{"clean_path_redirect", "GET", "/ordinary//x", "", 301},
		{"dot_path_redirect", "GET", "/ordinary/../x", "", 301},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, _ := newReceiveAdmissionHandler(t, false)
			if tc.status == 301 {
				tc.status = unmodifiedMuxRedirectStatus(t, tc.path)
			}
			assertUnreadBodyRejectionEOF(t, handler, tc.method, tc.path, tc.headers, tc.status)
		})
	}
}

func TestReceiveAdmissionMuxResponsesWithoutBody(t *testing.T) {
	handler, _ := newReceiveAdmissionHandler(t, false)
	for _, tc := range []struct {
		method, path, location string
		status                 int
	}{
		{"GET", "/nyan", "/nyan/", 301},
		{"GET", "/ordinary//x?q=1", "/ordinary/x?q=1", 301},
		{"OPTIONS", "/ordinary", "", 204},
	} {
		if tc.status == 301 {
			tc.status = unmodifiedMuxRedirectStatus(t, tc.path)
		}
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.method == "OPTIONS" {
			req.Header.Set("Access-Control-Request-Method", "POST")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.status || rec.Header().Get("Location") != tc.location {
			t.Fatalf("%s status=%d location=%s", tc.path, rec.Code, rec.Header().Get("Location"))
		}
		if req.Close || rec.Header().Get("Connection") == "close" {
			t.Fatalf("body-free request unnecessarily closed: %s", tc.path)
		}
	}
}

// Compare with the standard mux: redirect status differs between Go versions.
func unmodifiedMuxRedirectStatus(t *testing.T, path string) int {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/nyan/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) {})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code < 300 || rec.Code >= 400 {
		t.Fatalf("expected standard mux redirect: %d", rec.Code)
	}
	return rec.Code
}

func TestSQLResultLimitsConfiguration(t *testing.T) {
	for _, tc := range []struct {
		input       string
		rows, bytes int
		bad         bool
	}{
		{`{}`, 10000, 4 << 20, false},
		{`{"sqlResultLimits":{}}`, 10000, 4 << 20, false},
		{`{"sqlResultLimits":{"maxRows":0,"maxBytes":0}}`, 10000, 4 << 20, false},
		{`{"sqlResultLimits":{"maxRows":100000,"maxBytes":33554432}}`, 100000, 32 << 20, false},
		{`{"sqlResultLimits":{"maxRows":2}}`, 2, 4 << 20, false},
		{`{"sqlResultLimits":{"maxBytes":1}}`, 10000, 1, false},
		{`{"sqlResultLimits":{"maxRows":-1}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxBytes":-1}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxRows":1.5}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxBytes":1.5}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxRows":"100000"}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxBytes":"32MiB"}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxRows":true}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxRows":9223372036854775808}}`, 0, 0, true},
		{`{"sqlResultLimits":{"maxBytes":9223372036854775808}}`, 0, 0, true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var cfg Config
			err := json.Unmarshal([]byte(tc.input), &cfg)
			if tc.bad {
				if err == nil {
					t.Fatal("invalid SQL limit accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.SQLResultLimits.rowLimit() != tc.rows || cfg.SQLResultLimits.byteLimit() != tc.bytes {
				t.Fatalf("wrong effective limits: %+v", cfg.SQLResultLimits)
			}
		})
	}
}

func queryTestRowsJSON(t *testing.T, query string, args ...interface{}) ([]byte, error) {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	result, resultErr := RowsToJSON(rows)
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	return result, resultErr
}

func TestSQLResultLimitsRowBoundaries(t *testing.T) {
	setTestSQLiteDB(t)
	old := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = old })
	for _, tc := range []struct {
		name        string
		limit, rows int
		bad         bool
	}{
		{"default exact", 0, 10000, false},
		{"default exceeded", 0, 10001, true},
		{"raised exact", 10001, 10001, false},
		{"raised exceeded", 10001, 10002, true},
		{"lowered exact", 2, 2, false},
		{"lowered exceeded", 2, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: tc.limit}
			body, err := queryTestRowsJSON(t, `WITH RECURSIVE counter(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM counter WHERE n < ?) SELECT n FROM counter`, tc.rows)
			if tc.bad {
				if err == nil || !strings.Contains(err.Error(), "maximum row count") || body != nil {
					t.Fatalf("oversized result was not rejected: err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var rows []map[string]interface{}
			if err := json.Unmarshal(body, &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != tc.rows {
				t.Fatalf("rows=%d, want %d", len(rows), tc.rows)
			}
		})
	}
}

func TestSQLResultLimitsByteBoundaries(t *testing.T) {
	setTestSQLiteDB(t)
	old := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = old })
	for _, tc := range []struct{ name, query, want string }{
		{"string", `SELECT 'a' AS value`, `[{"value":"a"}]`},
		{"escaped string", `SELECT '<>&' AS value`, `[{"value":"\u003c\u003e\u0026"}]`},
		{"UTF8", `SELECT '猫' AS "項目"`, `[{"項目":"猫"}]`},
		{"JSON blob", `SELECT CAST('{"x":1}' AS BLOB) AS value`, `[{"value":{"x":1}}]`},
		{"plain blob", `SELECT CAST('abc' AS BLOB) AS value`, `[{"value":"abc"}]`},
		{"null", `SELECT NULL AS value`, `[{"value":null}]`},
		{"array separator", `SELECT 1 AS value UNION ALL SELECT 2`, `[{"value":1},{"value":2}]`},
		{"no rows", `SELECT 1 AS value WHERE 0`, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.SQLResultLimits = SQLResultLimitsConfig{MaxBytes: len(tc.want)}
			body, err := queryTestRowsJSON(t, tc.query)
			if err != nil || string(body) != tc.want {
				t.Fatalf("body=%s err=%v", body, err)
			}
			config.SQLResultLimits.MaxBytes--
			body, err = queryTestRowsJSON(t, tc.query)
			if err == nil || !strings.Contains(err.Error(), "maximum JSON size") || body != nil {
				t.Fatalf("one byte over limit was not rejected: body=%s err=%v", body, err)
			}
		})
	}
	config.SQLResultLimits = SQLResultLimitsConfig{MaxBytes: 1}
	if _, err := queryTestRowsJSON(t, `SELECT 1 AS value`); err == nil {
		t.Fatal("one-byte limit ignored")
	}

	large := strings.Repeat("x", (4<<20)+1)
	for _, query := range []string{`SELECT ? AS value`, `SELECT CAST(? AS BLOB) AS value`} {
		config.SQLResultLimits = SQLResultLimitsConfig{}
		if _, err := queryTestRowsJSON(t, query, large); err == nil {
			t.Fatal("default byte limit ignored")
		}
		config.SQLResultLimits.MaxBytes = 32 << 20
		body, err := queryTestRowsJSON(t, query, large)
		if err != nil || len(body) != len(large)+len(`[{"value":""}]`) {
			t.Fatalf("raised byte limit failed: bytes=%d err=%v", len(body), err)
		}
	}
}

func TestSQLResultLimitsAcrossCallPaths(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	old := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = old })
	sqlPath := filepath.Join(t.TempDir(), "rows.sql")
	writeTestFile(t, sqlPath, `SELECT 1 AS value UNION ALL SELECT 2`)
	quotedPath, _ := json.Marshal(sqlPath)
	script := writeTestScript(t, fmt.Sprintf(`({success:true,status:200,result:nyanRunSQL(%s)});`, quotedPath))
	setTestSQLFiles(t, map[string]APIConfig{"rows": {SQL: []string{sqlPath}}, "tool": {Script: script}})
	for _, route := range []string{"http", "jsonrpc", "nyanCallMe", "script", "mcp_http", "mcp_stdio"} {
		for _, limit := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/limit%d", route, limit), func(t *testing.T) {
				config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: limit}
				rejected := false
				switch route {
				case "http":
					rec := httptest.NewRecorder()
					handleRequest(rec, httptest.NewRequest("GET", "/rows", nil))
					rejected = rec.Code != http.StatusOK
				case "jsonrpc":
					rec := httptest.NewRecorder()
					req := httptest.NewRequest("POST", "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"rows","params":{}}`))
					req.Header.Set("Content-Type", "application/json")
					handleJSONRPC(rec, req)
					rejected = decodeTestJSONObject(t, rec.Body.Bytes())["error"] != nil
				case "nyanCallMe":
					_, err := callNyanAPIFromVM("rows", nil)
					rejected = err != nil
				case "script":
					_, err := runScript([]string{script}, nil)
					rejected = err != nil
				case "mcp_http", "mcp_stdio":
					server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "tool"}}}
					message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":{}}}`
					var response map[string]interface{}
					if route == "mcp_http" {
						rec := performTestMCPRequest(t, currentAPISnapshot(), server, message, "")
						response = decodeTestJSONObject(t, rec.Body.Bytes())
					} else {
						state := mcpStdioReady
						response, _ = handleMCPStdioMessage(currentAPISnapshot(), "mcp", server, &state, []byte(message))
					}
					toolResult, ok := response["result"].(map[string]interface{})
					if !ok {
						t.Fatalf("unexpected MCP response: %#v", response)
					}
					rejected = toolResult["isError"] == true
				}
				if rejected != (limit == 1) {
					t.Fatalf("rejected=%t with limit=%d", rejected, limit)
				}
			})
		}
	}
}

func TestSQLResultLimitsRollBackScript(t *testing.T) {
	testDB := setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	old := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = old })
	config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: 1}
	if _, err := testDB.Exec(`CREATE TABLE saved (value INTEGER)`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "insert.sql"), `INSERT INTO saved VALUES (1)`)
	writeTestFile(t, filepath.Join(dir, "read.sql"), `SELECT 1 AS value UNION ALL SELECT 2`)
	insertPath, _ := json.Marshal(filepath.Join(dir, "insert.sql"))
	readPath, _ := json.Marshal(filepath.Join(dir, "read.sql"))
	script := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%s); nyanRunSQL(%s);`, insertPath, readPath))
	if _, err := runScript([]string{script}, nil); err == nil || !strings.Contains(err.Error(), "maximum row count") {
		t.Fatalf("err=%v", err)
	}
	var count int
	if err := testDB.QueryRow(`SELECT COUNT(*) FROM saved`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("limit failure committed %d rows", count)
	}
}

func TestCaughtSQLFailuresRollbackSharedExecution(t *testing.T) {
	for _, scenario := range []struct {
		name, query, failure string
	}{
		{"row_error", `SELECT abs(-9223372036854775808) AS value`, "integer overflow"},
		{"result_limit", `SELECT 1 AS value UNION ALL SELECT 2`, "maximum row count"},
		{"missing_file", "", "failed to read SQL file"},
		{"argument_getter", `SELECT 1 AS value`, "argument getter failed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			database := setTestSQLiteDB(t)
			resetJavascriptInclude(t)
			oldLimits := config.SQLResultLimits
			t.Cleanup(func() { config.SQLResultLimits = oldLimits })
			config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: 1}
			if _, err := database.Exec(`CREATE TABLE saved (value INTEGER)`); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			insert, query := filepath.Join(dir, "insert.sql"), filepath.Join(dir, "query.sql")
			writeTestFile(t, insert, `INSERT INTO saved VALUES (1)`)
			if scenario.query != "" {
				writeTestFile(t, query, scenario.query)
			}
			arguments := `{}`
			if scenario.name == "argument_getter" {
				arguments = `{get value(){throw new Error("argument getter failed");}}`
			}
			script := writeTestScript(t, fmt.Sprintf(`
nyanRunSQL(%q);
try { nyanRunSQL(%q, %s); } catch(e) { nyanAllParams.caught = String(e); }
({success:true});`, insert, query, arguments))
			params := map[string]interface{}{}
			_, err := runScript([]string{script}, params)
			if err == nil || !strings.Contains(err.Error(), scenario.failure) {
				t.Fatalf("caught failure did not abort transaction: %v", err)
			}
			if caught, _ := params["caught"].(string); !strings.Contains(caught, scenario.failure) {
				t.Fatalf("JavaScript did not receive original exception: %#v", params)
			}
			var count int
			if err := database.QueryRow(`SELECT COUNT(*) FROM saved`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("rows=%d err=%v", count, err)
			}
			if database.Stats().InUse != 0 {
				t.Fatal("SQL failure leaked a connection")
			}
		})
	}
}

func TestNestedCheckCancellationRollsBack(t *testing.T) {
	for _, stage := range []string{"paramCheck", "outCheck"} {
		for _, location := range []string{"body", "getter"} {
			t.Run(stage+"/"+location, func(t *testing.T) {
				resetJavascriptInclude(t)
				dir := t.TempDir()
				// Cancellation can discard the SQLite connection; persist the fixture
				// so rollback can be verified using the replacement connection.
				database, err := sql.Open("sqlite3", filepath.Join(dir, "test.db"))
				if err != nil {
					t.Fatal(err)
				}
				oldDB, oldDBType := db, dbType
				db, dbType = database, "sqlite3"
				database.SetMaxOpenConns(1)
				t.Cleanup(func() {
					_ = database.Close()
					db, dbType = oldDB, oldDBType
				})
				if _, err := database.Exec(`CREATE TABLE saved (value INTEGER)`); err != nil {
					t.Fatal(err)
				}
				insert := filepath.Join(dir, "insert.sql")
				writeTestFile(t, insert, `INSERT INTO saved VALUES (1)`)
				loop := `nyanRequest.entered = true; const until = Date.now()+2000; while(Date.now()<until) {}`
				checkCode := loop + `; ({success:true,status:200});`
				if location == "getter" {
					checkCode = `({success:true,status:200,get value(){` + loop + `; return 1;}});`
				}
				check := writeTestScript(t, checkCode)
				child := APIConfig{Script: writeTestScript(t, `({success:true,status:200});`)}
				if stage == "paramCheck" {
					child.ParamCheck = check
				} else {
					child.OutCheck = check
				}
				snapshot := newAPIConfigSnapshot(map[string]APIConfig{"child": child}, filepath.Join(dir, "api.json"), [32]byte{})
				parent := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); nyanCallMe({api:"child"});`, insert))
				request := map[string]interface{}{}
				params := map[string]interface{}{"nyan_request": request}
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				defer cancel()
				started := time.Now()
				_, err = runScriptInExecution(ctx, snapshot, []string{parent}, params, APIRuntimeConfig{}, false, nil)
				if elapsed := time.Since(started); err == nil || elapsed > time.Second {
					t.Fatalf("check ignored cancellation: elapsed=%v err=%v", elapsed, err)
				}
				if request["entered"] != true {
					t.Fatal("check did not reach the cancellable JavaScript")
				}
				var count int
				if err := database.QueryRow(`SELECT COUNT(*) FROM saved`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("rows=%d err=%v", count, err)
				}
				if database.Stats().InUse != 0 {
					t.Fatal("cancelled check leaked a connection")
				}
			})
		}
	}
}

func TestCancelledCheckDoesNotExecute(t *testing.T) {
	resetJavascriptInclude(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	params := map[string]interface{}{}
	check := writeTestScript(t, `nyanAllParams.executed = true; ({success:true,status:200});`)
	_, _, _, _, err := runCheckScriptInExecution(context.Background(), newAPIConfigSnapshot(nil, "", [32]byte{}), check, params, nil, &sqlExecution{ctx: ctx})
	if err == nil || params["executed"] != nil {
		t.Fatalf("cancelled check ran: params=%v err=%v", params, err)
	}
}

func TestJavascriptIncludeCacheAcrossRuntimes(t *testing.T) {
	setTestSQLiteDB(t)
	old := config
	t.Cleanup(func() { config = old })
	for _, cached := range []bool{false, true} {
		for _, runtimeName := range []string{"check", "script", "restricted"} {
			t.Run(fmt.Sprintf("%s/cache%t", runtimeName, cached), func(t *testing.T) {
				dir := t.TempDir()
				first, second := filepath.Join(dir, "first.js"), filepath.Join(dir, "second.js")
				writeInclude := func(value string) { writeTestFile(t, first, fmt.Sprintf(`var sharedCount=0; const prefix=%q;`, value)) }
				writeInclude("original")
				writeTestFile(t, second, `const sharedValue=prefix+"!";`)
				config = old
				config.JavascriptInclude = []string{"first.js", "second.js"}
				config.JavascriptIncludeCache = cached
				adjustPaths(dir, &config)
				if err := config.prepareJavascriptIncludes(); err != nil {
					t.Fatal(err)
				}
				script := filepath.Join(dir, "body.js")
				writeBody := func(value string) {
					writeTestFile(t, script, fmt.Sprintf(`({success:true,status:200,value:sharedValue,count:++sharedCount,body:%q});`, value))
				}
				writeBody("one")
				run := func() (string, error) {
					if runtimeName == "check" {
						_, _, _, body, err := runCheckScriptWithSnapshot(nil, script, nil, nil)
						return body, err
					}
					return runScriptWithRuntimeWithSnapshot(nil, []string{script}, nil, APIRuntimeConfig{}, runtimeName == "restricted")
				}
				assertResult := func(value, bodyValue string) {
					t.Helper()
					body, err := run()
					if err != nil {
						t.Fatal(err)
					}
					result := decodeTestJSONObject(t, []byte(body))
					if result["value"] != value+"!" || result["count"] != float64(1) || result["body"] != bodyValue {
						t.Fatalf("unexpected script result: %#v", result)
					}
				}
				// Changing the file before the first call distinguishes startup
				// caching from a cache populated on first execution.
				writeInclude("changed")
				want := "changed"
				if cached {
					want = "original"
				}
				assertResult(want, "one")
				writeBody("two")
				assertResult(want, "two")
				assertResult(want, "two") // JS variables are fresh on every execution.
				if err := os.Remove(first); err != nil {
					t.Fatal(err)
				}
				if cached {
					assertResult("original", "two")
				} else if _, err := run(); err == nil {
					t.Fatal("uncached missing file was ignored")
				}
				writeInclude("restarted")
				// A new startup preparation loads the new source.
				if err := config.prepareJavascriptIncludes(); err != nil {
					t.Fatal(err)
				}
				assertResult("restarted", "two")
			})
		}
	}
}

func TestJavascriptIncludeCacheStartupValidation(t *testing.T) {
	for _, tc := range []struct {
		input  string
		cached bool
		bad    bool
	}{
		{`{}`, false, false},
		{`{"javascript_include_cache":false}`, false, false},
		{`{"javascript_include_cache":true}`, true, false},
		{`{"javascript_include_cache":"true"}`, false, true},
	} {
		var cfg Config
		err := json.Unmarshal([]byte(tc.input), &cfg)
		if (err != nil) != tc.bad || cfg.JavascriptIncludeCache != tc.cached {
			t.Fatalf("input=%s cfg=%+v err=%v", tc.input, cfg, err)
		}
	}
	dir := t.TempDir()
	present, missing := filepath.Join(dir, "present.js"), filepath.Join(dir, "missing.js")
	writeTestFile(t, present, `const present=true;`)
	cfg := Config{JavascriptInclude: []string{present, missing}, JavascriptIncludeCache: true}
	if err := cfg.prepareJavascriptIncludes(); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing include error=%v", err)
	}
	if _, err := cfg.javascriptIncludes(); err == nil {
		t.Fatal("partially populated cache was usable")
	}
	cfg.JavascriptIncludeCache = false
	if err := cfg.prepareJavascriptIncludes(); err != nil {
		t.Fatalf("disabled cache read files at startup: %v", err)
	}
	if _, err := cfg.javascriptIncludes(); err == nil {
		t.Fatal("missing uncached file was ignored")
	}
	cfg = Config{JavascriptIncludeCache: true}
	if err := cfg.prepareJavascriptIncludes(); err != nil {
		t.Fatal(err)
	}
	if source, err := cfg.javascriptIncludes(); err != nil || source != "" {
		t.Fatalf("empty includes: source=%q err=%v", source, err)
	}
}

func TestJavascriptIncludeCacheConcurrentChecks(t *testing.T) {
	old := config
	t.Cleanup(func() { config = old })
	include := writeTestScript(t, `var count=0;`)
	check := writeTestScript(t, `({success:++count===1,status:200});`)
	config.JavascriptInclude = []string{include}
	config.JavascriptIncludeCache = true
	if err := config.prepareJavascriptIncludes(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(include); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	failures := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _, _, _, err := runCheckScriptWithSnapshot(nil, check, nil, nil)
			if err != nil {
				failures <- err
			} else if !ok {
				failures <- fmt.Errorf("JS state leaked between requests")
			}
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
}

func TestNyanAcceptedParamsKeysAlwaysArray(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
		want string
	}{
		{"nil", nil, `[]`},
		{"empty", []string{}, `[]`},
		{"populated", []string{"id", "name"}, `["id","name"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := goja.New()
			registerNyanFuncs(vm, nil, nil, tc.keys)
			value, err := vm.RunString(`
				if (!Array.isArray(nyanAcceptedParamsKeys)) {
					throw new Error("nyanAcceptedParamsKeys must be an array");
				}
				const keys = [];
				nyanAcceptedParamsKeys.forEach(key => keys.push(key));
				JSON.stringify(keys);
			`)
			if err != nil {
				t.Fatal(err)
			}
			if value.String() != tc.want {
				t.Fatalf("accepted keys=%s, want %s", value.String(), tc.want)
			}
		})
	}
}

func TestNyanRequestCheckWithoutSQLParameters(t *testing.T) {
	setTestSQLiteDB(t)
	old := config
	t.Cleanup(func() { config = old })
	config.JavascriptInclude = []string{filepath.Join("javascript", "lib", "nyanRequestCheck.js")}
	config.JavascriptIncludeCache = false
	check := writeTestScript(t, `nyanRequestCheck(); ({success:true,status:200});`)
	script := writeTestScript(t, `nyanRequestCheck(); ({success:true,status:200,result:nyanAcceptedParamsKeys.length});`)
	sqlFile := filepath.Join(t.TempDir(), "no_parameters.sql")
	writeTestFile(t, sqlFile, `SELECT 1 AS value;`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"sql":    {SQL: []string{sqlFile}, ParamCheck: check},
		"script": {Script: script, ParamCheck: check},
	}, "", [sha256.Size]byte{})
	for _, api := range []string{"sql", "script"} {
		t.Run(api, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handleRequestWithSnapshot(snapshot, rec, httptest.NewRequest("GET", "/"+api, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("parameterless API failed: status=%d body=%s", rec.Code, rec.Body.String())
			}
			response := decodeTestJSONObject(t, rec.Body.Bytes())
			if response["success"] != true || (api == "script" && response["result"] != float64(0)) {
				t.Fatalf("unexpected response: %#v", response)
			}
		})
	}
	t.Run("restricted", func(t *testing.T) {
		body, err := runScriptWithRuntimeWithSnapshot(snapshot, []string{script}, nil, APIRuntimeConfig{}, true)
		if err != nil {
			t.Fatal(err)
		}
		response := decodeTestJSONObject(t, []byte(body))
		if response["success"] != true || response["result"] != float64(0) {
			t.Fatalf("unexpected restricted result: %#v", response)
		}
	})
}

func TestRegressionSQLConditionalUppercaseParameter(t *testing.T) {
	setTestSQLiteDB(t)
	if _, err := db.Exec(`CREATE TABLE items (org_id INTEGER); INSERT INTO items VALUES (1),(2)`); err != nil {
		t.Fatal(err)
	}
	source := `SELECT org_id FROM items /*BEGIN*/ WHERE /*IF ORG_ID != null*/ org_id = /*ORG_ID*/0 /*END*/ /*END*/`
	params := map[string]interface{}{"ORG_ID": int64(1)}
	query, args, err := prepareQueryWithParams(processConditionals(processWhereBlock(source, params), params), params)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("generated SQL=%q; args=%#v", query, args)
	got, err := queryTestRowsJSON(t, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `[{"org_id":1}]` {
		t.Fatalf("provided ORG_ID filter disappeared: %s", got)
	}
}

func TestRegressionSQLRunPreservesLiteralWhitespace(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	if _, err := db.Exec(`CREATE TABLE items (value TEXT)`); err != nil {
		t.Fatal(err)
	}
	sqlPath := filepath.Join(t.TempDir(), "literal.sql")
	writeTestFile(t, sqlPath, "INSERT INTO items(value) VALUES ('a  b\nc')")
	scriptPath := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); ({success:true,status:200});`, sqlPath))
	if _, err := runScript([]string{scriptPath}, nil); err != nil {
		t.Fatal(err)
	}
	var value string
	if err := db.QueryRow(`SELECT value FROM items`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "a  b\nc" {
		t.Fatalf("SQL literal modified when stored: got %q, want %q", value, "a  b\nc")
	}
}

func TestRegressionSQLConditionalOnlySecondParameter(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER, name TEXT, category TEXT); INSERT INTO items VALUES (1,'book 1','book');`); err != nil {
		t.Fatal(err)
	}
	source := `SELECT id, name, category FROM items
/*BEGIN*/
WHERE
  /*IF id != null*/ id = /*id*/1 /*END*/
  /*IF category != null*/ AND category = /*category*/'book' /*END*/
/*END*/;`
	params := map[string]interface{}{"category": "book"}
	query, args, err := prepareQueryWithParams(processConditionals(processWhereBlock(source, params), params), params)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("generated SQL: %s; args=%#v", query, args)
	sqlPath := filepath.Join(t.TempDir(), "conditional.sql")
	writeTestFile(t, sqlPath, source)
	setTestSQLFiles(t, map[string]APIConfig{"review": {SQL: []string{sqlPath}}})
	request := httptest.NewRequest(http.MethodGet, "/?api=review&category=book", nil)
	request.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
	response := httptest.NewRecorder()
	unifiedHandler(response, request)
	if response.Code != 200 {
		t.Fatalf("README conditional example returned HTTP %d: %s", response.Code, response.Body.String())
	}
}

func TestRegressionSQLQuoteEscapedDefault(t *testing.T) {
	setTestSQLiteDB(t)
	if _, err := db.Exec(`CREATE TABLE items (name TEXT); INSERT INTO items VALUES ('replacement');`); err != nil {
		t.Fatal(err)
	}
	query, args, err := prepareQueryWithParams(`SELECT name FROM items WHERE name = /*name*/'O''Reilly'`, map[string]interface{}{"name": "replacement"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("generated SQL=%q; args=%#v", query, args)
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("valid standard SQL string default caused error: %v", err)
	}
	defer rows.Close()
	result, err := RowsToJSON(rows)
	if err != nil || string(result) != `[{"name":"replacement"}]` {
		t.Fatalf("result=%s; error=%v", result, err)
	}
}

func TestRegressionSQLJSONPreservesLargeIntegers(t *testing.T) {
	setTestSQLiteDB(t)
	got, err := queryTestRowsJSON(t, `SELECT CAST('{"id":9007199254740993}' AS BLOB) AS document`)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"document":{"id":9007199254740993}}]`
	if string(got) != want {
		t.Fatalf("JSON integer corrupted: got %s want %s", got, want)
	}
}

func TestRegressionMCPStdioScopeMutation(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	script := writeTestScript(t, `nyanAllParams.mcp_principal.scopes[0] = "changed"; ({success:true});`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"tool": {Script: script, Scopes: []string{"tool:read"}}}, "", [32]byte{})
	_, err := executeMCPToolForStdio(snapshot, MCPToolConfig{API: "tool"}, map[string]interface{}{}, json.RawMessage("1"))
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Definitions["tool"].Scopes[0] != "tool:read" {
		t.Fatalf("tool mutated snapshot scopes: %#v", snapshot.Definitions["tool"].Scopes)
	}
}

func TestRegressionNestedTransaction(t *testing.T) {
	for _, failure := range []string{"", "parent", "child", "caught_child"} {
		t.Run(failure, func(t *testing.T) {
			resetJavascriptInclude(t)
			database := setTestSQLiteDB(t)
			if _, err := database.Exec(`CREATE TABLE items (value TEXT)`); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			insert := filepath.Join(dir, "insert.sql")
			selectSQL := filepath.Join(dir, "select.sql")
			writeTestFile(t, insert, `INSERT INTO items VALUES (/*value*/'default')`)
			writeTestFile(t, selectSQL, `SELECT COUNT(*) AS count FROM items`)
			childCode := fmt.Sprintf(`nyanRunSQL(%q,{value:"child"}); nyanCallMe({api:"read"});`, insert)
			if failure == "child" || failure == "caught_child" {
				childCode += `throw new Error("child failed");`
			}
			parentCode := fmt.Sprintf(`nyanRunSQL(%q,{value:"parent"});`, insert)
			call := `nyanCallMe({api:"child"});`
			if failure == "caught_child" {
				call = `try { nyanCallMe({api:"child"}); } catch(e) {}`
			}
			parentCode += call
			if failure == "parent" {
				parentCode += `throw new Error("parent failed");`
			}
			parentCode += `nyanCallMe({api:"read"});`
			snapshot := newAPIConfigSnapshot(map[string]APIConfig{
				"child": {Script: writeTestScript(t, childCode), ParamCheck: writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); ({success:true,status:200});`, selectSQL))},
				"read":  {SQL: []string{selectSQL}},
			}, filepath.Join(dir, "api.json"), [32]byte{})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			body, err := runScriptInExecution(ctx, snapshot, []string{writeTestScript(t, parentCode)}, nil, APIRuntimeConfig{}, false, nil)
			if failure == "" {
				if err != nil || !strings.Contains(body, `"count":2`) {
					t.Fatalf("body=%s err=%v", body, err)
				}
			} else if err == nil {
				t.Fatalf("%s did not abort the transaction: %s", failure, body)
			}
			var count int
			if err := database.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 0
			if failure == "" {
				want = 2
			}
			if count != want {
				t.Fatalf("committed rows=%d want=%d", count, want)
			}
			if database.Stats().InUse != 0 {
				t.Fatal("connection leaked")
			}
		})
	}
}

func TestRegressionNestedTransactionConcurrent(t *testing.T) {
	resetJavascriptInclude(t)
	database := setTestSQLiteDB(t)
	database.SetMaxOpenConns(2)
	dir := t.TempDir()
	query := filepath.Join(dir, "select.sql")
	writeTestFile(t, query, `SELECT 42 AS answer`)
	child := writeTestScript(t, `nyanCallMe({api:"sql"});`)
	parent := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); nyanCallMe({api:"child"});`, query))
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"sql": {SQL: []string{query}}, "child": {Script: child}}, filepath.Join(dir, "api.json"), [32]byte{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			body, err := runScriptInExecution(ctx, snapshot, []string{parent}, nil, APIRuntimeConfig{}, false, nil)
			if err == nil && !strings.Contains(body, `"answer":42`) {
				err = fmt.Errorf("unexpected body %s", body)
			}
			done <- err
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if database.Stats().InUse != 0 {
		t.Fatal("connection leaked")
	}
}

func TestRegressionNestedPushAfterCommit(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprint(abort), func(t *testing.T) {
			resetJavascriptInclude(t)
			database := setTestSQLiteDB(t)
			oldHub := hub
			hub = NewHub()
			t.Cleanup(func() { hub = oldHub })
			if _, err := database.Exec(`CREATE TABLE items (value TEXT)`); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			insert := filepath.Join(dir, "insert.sql")
			query := filepath.Join(dir, "read.sql")
			marker := filepath.Join(dir, "pushed")
			writeTestFile(t, insert, `INSERT INTO items VALUES ('child')`)
			writeTestFile(t, query, `SELECT COUNT(*) AS count FROM items`)
			child := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); ({success:true,status:200});`, insert))
			push := writeTestScript(t, fmt.Sprintf(`const rows=nyanRunSQL(%q); if(rows[0].count!==1) throw new Error("uncommitted data"); nyanWriteTextFile(%q,"sent"); ({success:true});`, query, marker))
			snapshot := newAPIConfigSnapshot(map[string]APIConfig{"child": {Script: child, Push: "events"}, "events": {Script: push}}, filepath.Join(dir, "api.json"), [32]byte{})
			code := fmt.Sprintf(`nyanCallMe({api:"child"}); if(nyanGetFile(%q)!==null) throw new Error("Push ran before commit");`, marker)
			if abort {
				code += `throw new Error("rollback");`
			} else {
				code += `({success:true});`
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := runScriptInExecution(ctx, snapshot, []string{writeTestScript(t, code)}, nil, APIRuntimeConfig{}, false, nil)
			if (err != nil) != abort {
				t.Fatalf("abort=%t err=%v", abort, err)
			}
			data, readErr := os.ReadFile(marker)
			if abort {
				if !os.IsNotExist(readErr) {
					t.Fatalf("rolled back Push ran: %s %v", data, readErr)
				}
			} else if readErr != nil || string(data) != "sent" {
				t.Fatalf("Push missing: %s %v", data, readErr)
			}
		})
	}
}

func TestRegressionScriptDeadlineAndExport(t *testing.T) {
	for _, scenario := range []string{"getter_loop", "getter_throw", "db_wait", "no_sql"} {
		t.Run(scenario, func(t *testing.T) {
			resetJavascriptInclude(t)
			database := setTestSQLiteDB(t)
			query := filepath.Join(t.TempDir(), "select.sql")
			writeTestFile(t, query, `SELECT 1`)
			code := `({ok:true});`
			switch scenario {
			case "getter_loop":
				code = `({get value(){while(true){} }});`
			case "getter_throw":
				code = `({get value(){throw new Error("export failed");}});`
			case "db_wait", "no_sql":
				held, err := database.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer held.Rollback()
				if scenario == "db_wait" {
					code = fmt.Sprintf(`nyanRunSQL(%q);`, query)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			started := time.Now()
			body, err := runScriptInExecution(ctx, newAPIConfigSnapshot(nil, "", [32]byte{}), []string{writeTestScript(t, code)}, nil, APIRuntimeConfig{Capabilities: []string{"sql"}, SQLFiles: []string{query}}, true, nil)
			if scenario == "no_sql" {
				if err != nil || body != `{"ok":true}` {
					t.Fatalf("unnecessary DB wait: %s %v", body, err)
				}
			} else if err == nil {
				t.Fatalf("%s unexpectedly succeeded: %s", scenario, body)
			}
			if time.Since(started) > time.Second {
				t.Fatalf("deadline was not enforced: %v", time.Since(started))
			}
		})
	}
}

func TestRegressionGetterFailureRollsBack(t *testing.T) {
	resetJavascriptInclude(t)
	database := setTestSQLiteDB(t)
	if _, err := database.Exec(`CREATE TABLE items (value TEXT)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "insert.sql")
	writeTestFile(t, path, `INSERT INTO items VALUES ('value')`)
	script := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); ({get value(){throw new Error("bad getter");}});`, path))
	if _, err := runScript([]string{script}, nil); err == nil {
		t.Fatal("getter failure ignored")
	}
	var count int
	if err := database.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("count=%d err=%v", count, err)
	}
}

func TestRegressionHotReloadConcurrentEditRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.json")
	writeTestFile(t, path, `{"active":{"description":"initial"}}`)
	initial := loadTestAPIConfig(t, path)
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, path, `{"candidate":{"description":"intermediate"}}`)
	observed, reloaded, err := reloadAPIConfigGraphWithLoader(path, initial.Snapshot.Files, func(path string) (*apiConfigLoadResult, map[string]APIFileState, bool, error) {
		loaded, discovered, err := loadAPIConfigFileAttempt(path)
		if err != nil {
			t.Fatal(err)
		}
		// Edit at the exact boundary between parsing and consistency verification.
		writeTestFile(t, path, `{"final":{"description":"stable"}}`)
		return nil, discovered, false, verifyAPIFileStates(loaded.Snapshot.Files)
	})
	if err == nil || reloaded {
		t.Fatalf("concurrent candidate published: reload=%t err=%v", reloaded, err)
	}
	if _, ok := currentAPISnapshot().Definitions["active"]; !ok {
		t.Fatal("active configuration lost")
	}
	_, reloaded, err = reloadAPIConfigGraphIfChanged(path, observed)
	if err != nil || !reloaded {
		t.Fatalf("stable final config not retried: reload=%t err=%v", reloaded, err)
	}
	if _, ok := currentAPISnapshot().Definitions["final"]; !ok {
		t.Fatal("final configuration missing")
	}
}

func TestRegressionExternalPrincipalInjection(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "private.txt"), "private-marker")
	privateCheck := writeTestScript(t, `const p=nyanAllParams.mcp_principal; const allowed=!!p && p.role==="admin"; ({success:allowed,status:allowed?200:403});`)
	cleanCheck := writeTestScript(t, `const clean=nyanAllParams.mcp_principal===undefined && nyanAllParams.nyan_guard===undefined; ({success:clean,status:clean?200:403});`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"private": {Type: apiTypePublic, Path: dir, ParamCheck: privateCheck},
		"test":    {ParamCheck: cleanCheck, Script: writeTestScript(t, `({success:true,result:{principal:!!nyanAllParams.mcp_principal,guard:!!nyanAllParams.nyan_guard,request:nyanRequest}});`)},
	}, filepath.Join(dir, "api.json"), [32]byte{})
	setTestAPISnapshot(t, snapshot)
	handler := newServiceHTTPHandler()
	for _, path := range []string{"/private/private.txt", "/private/private.txt?mcp_principal=" + url.QueryEscape(`{"role":"admin"}`)} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", path, nil))
		if recorder.Code != 403 || strings.Contains(recorder.Body.String(), "private-marker") {
			t.Fatalf("private file exposed: %d %s", recorder.Code, recorder.Body.String())
		}
	}
	cases := []struct{ name, method, path, contentType, body string }{
		{"query", "GET", "/test?mcp_principal=%7B%22role%22%3A%22admin%22%7D&nyan_guard=true", "", ""},
		{"json", "POST", "/test", "application/json", `{"mcp_principal":{"role":"admin"},"nyan_guard":true}`},
		{"form", "POST", "/test", "application/x-www-form-urlencoded", "mcp_principal=%7B%22role%22%3A%22admin%22%7D&nyan_guard=true"},
		{"rpc", "POST", "/nyan-rpc", "application/json", `{"jsonrpc":"2.0","id":1,"method":"test","params":{"mcp_principal":{"role":"admin"},"nyan_guard":true}}`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			req.Header.Set("Content-Type", test.contentType)
			req.SetBasicAuth(config.BasicAuth.Username, config.BasicAuth.Password)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			if recorder.Code != 200 {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			decoded := decodeTestJSONObject(t, recorder.Body.Bytes())
			if test.name == "rpc" {
				decoded = decoded["result"].(map[string]interface{})
			}
			result := decoded["result"].(map[string]interface{})
			if result["principal"] != false || result["guard"] != false {
				t.Fatalf("untrusted context reached script: %#v", result)
			}
			request := result["request"].(map[string]interface{})
			encoded, _ := json.Marshal(request)
			if !bytes.Contains(encoded, []byte("mcp_principal")) {
				t.Fatalf("original request metadata lost: %s", encoded)
			}
		})
	}
}

func TestRegressionSQLDirectivesAndComments(t *testing.T) {
	setTestSQLiteDB(t)
	resetJavascriptInclude(t)
	tests := []struct {
		name, source string
		params       map[string]interface{}
		want         string
	}{
		{"line_comment", "-- report query\nSELECT 42 AS answer", nil, `"answer":42`},
		{"block_comment", `/* report query */ /*note*/ SELECT 42 AS answer`, nil, `"answer":42`},
		{"literal_directive", `SELECT '/*IF x != null*/a  b/*END*/' AS value`, nil, `a  b`},
		{"literal_comment", "SELECT 'a  b\n-- c' AS value", nil, `a  b\n-- c`},
		{"quoted_default", `SELECT /*name*/'O''Reilly' AS value`, map[string]interface{}{"name": "replacement"}, `"value":"replacement"`},
		{"identifier_AND", `SELECT 42 AS answer /*IF BRAND != null*/ WHERE 0 /*END*/`, map[string]interface{}{"BRAND": 1}, `"result":[]`},
		{"compound_AND", `SELECT 42 AS answer /*IF a != null AND b != null*/ WHERE 0 /*END*/`, map[string]interface{}{"a": 1, "b": 1}, `"result":[]`},
		{"compound_OR", `SELECT 42 AS answer /*IF a != null OR b != null*/ WHERE 0 /*END*/`, map[string]interface{}{"b": 1}, `"result":[]`},
		{"nested_IF", `SELECT 42 AS answer /*IF a != null*/ /*IF b != null*/ WHERE 0 /*END*/ /*END*/`, map[string]interface{}{"a": 1, "b": 1}, `"result":[]`},
		{"multiple_BEGIN", `SELECT 42 AS answer /*BEGIN*/ WHERE /*IF a != null*/ AND 0 /*END*/ /*END*/ /*BEGIN*/ /*IF b != null*/ ORDER BY answer /*END*/ /*END*/`, map[string]interface{}{"a": 1, "b": 1}, `"result":[]`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "query.sql")
			writeTestFile(t, path, test.source)
			body, err := executeSQLAPI("test", []string{path}, test.params)
			if err != nil || !strings.Contains(string(body), test.want) {
				t.Fatalf("body=%s err=%v want=%s", body, err, test.want)
			}
		})
	}
	for _, source := range []string{
		`SELECT $$ /*IF x != null*/ a  b /*END*/ $$`,
		`SELECT $tag$ a  b -- c $tag$`,
		`SELECT 'a  b', "quoted  name", ` + "`backtick  name`",
	} {
		processed := processConditionals(processWhereBlock(source, nil), nil)
		query, args, err := prepareQueryWithParams(processed, nil)
		if err != nil {
			t.Fatal(err)
		}
		if query != source || len(args) != 0 {
			t.Fatalf("literal modified: %q -> %q (%v)", source, query, args)
		}
	}
	for _, source := range []string{`SELECT 'RETURNING' AS value`, `UPDATE items SET value='RETURNING'`, `UPDATE items SET value=1 /* RETURNING value */`} {
		if isReturningQuery(source) {
			t.Fatalf("non-keyword RETURNING matched: %s", source)
		}
	}
}

func TestRegressionReadmeConditionalCombinations(t *testing.T) {
	database := setTestSQLiteDB(t)
	if _, err := database.Exec(`CREATE TABLE items (id INTEGER,name TEXT,category TEXT); INSERT INTO items VALUES (1,'book1','book'),(2,'other','other')`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "query.sql")
	writeTestFile(t, path, `SELECT id,name,category FROM items /*BEGIN*/ WHERE /*IF id != null*/ id=/*id*/1 /*END*/ /*IF category != null*/ AND category=/*category*/'book' /*END*/ /*END*/;`)
	for _, test := range []struct {
		params map[string]interface{}
		count  int
	}{
		{nil, 2}, {map[string]interface{}{"id": 1}, 1}, {map[string]interface{}{"category": "book"}, 1}, {map[string]interface{}{"id": 1, "category": "book"}, 1}, {map[string]interface{}{"id": 2, "category": "book"}, 0},
	} {
		body, err := executeSQLAPI("test", []string{path}, test.params)
		if err != nil {
			t.Fatal(err)
		}
		var response struct{ Result []interface{} }
		if err := json.Unmarshal(body, &response); err != nil {
			t.Fatal(err)
		}
		if len(response.Result) != test.count {
			t.Fatalf("params=%v body=%s want rows=%d", test.params, body, test.count)
		}
	}
}

func TestRegressionReadmeOAuthValuesAndOrigin(t *testing.T) {
	request := httptest.NewRequest("POST", "https://example.test/token?state=abcd&tag=a&tag=b", strings.NewReader("code=abcd&scope=a&scope=b"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	params, err := mcpOAuthRequestParams(httptest.NewRecorder(), request)
	if err != nil {
		t.Fatal(err)
	}
	query := params["query"].(map[string]interface{})
	form := params["form"].(map[string]interface{})
	if query["state"] != "abcd" || form["code"] != "abcd" || !reflect.DeepEqual(query["tag"], []string{"a", "b"}) || !reflect.DeepEqual(form["scope"], []string{"a", "b"}) {
		t.Fatalf("unexpected OAuth input types: %#v", params)
	}
	for _, origin := range []string{"http://client.example", "https://client.example"} {
		if err := validateAllowedOrigins("test", []string{origin}); err != nil {
			t.Fatal(err)
		}
		if !requestOriginAllowed(origin, "https://server.example", []string{origin}) {
			t.Fatalf("configured origin rejected: %s", origin)
		}
	}
	if requestOriginAllowed("http://unregistered.example", "https://server.example", []string{"http://client.example"}) {
		t.Fatal("unregistered origin accepted")
	}
}

func TestRegressionWSClientReplyWhitespace(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	received := make(chan string, 1)
	serverErrors := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := u.Upgrade(w, r, nil)
		if err != nil {
			serverErrors <- err
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, []byte("trigger")); err != nil {
			serverErrors <- err
			return
		}
		_, body, err := conn.ReadMessage()
		if err != nil {
			serverErrors <- err
			return
		}
		received <- string(body)
	}))
	defer server.Close()
	script := writeTestScript(t, `"  reply \n";`)
	cfg := wsClientConfig{name: "review", scriptPath: script, connectURL: "ws" + strings.TrimPrefix(server.URL, "http")}
	client := newWSClientRuntime(cfg)
	done := make(chan error, 1)
	go func() { done <- client.connectAndListen(cfg) }()
	select {
	case actual := <-received:
		t.Logf("script result=%q actual WebSocket message=%q", "  reply \n", actual)
		if actual != "reply" {
			t.Errorf("ws_client must trim the reply as documented")
		}
	case err := <-serverErrors:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		client.update(nil)
		t.Fatal("WebSocket test timed out")
	}
	client.update(nil)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("WebSocket cleanup timed out")
	}
}

func TestConfigurationEnvironmentPaths(t *testing.T) {
	dir := t.TempDir()
	assets := filepath.Join(t.TempDir(), "assets with spaces")
	t.Setenv("NYAN_TEST_ASSETS", assets)
	t.Setenv("NYAN_TEST_CHILD", "sub/api.json")
	t.Setenv("NYAN_TEST_CHECK", "checks/input.js")
	t.Setenv("NYAN_TEST_LITERAL", "${NYAN_TEST_SECOND}.js")
	t.Setenv("NYAN_TEST_SECOND", "must-not-expand")
	rootPath := filepath.Join(dir, "api.json")
	writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"$NYAN_TEST_CHILD"}}`)
	writeTestFile(t, filepath.Join(dir, "sub", "api.json"), `{
		"sqlAPI":{"sql":["${NYAN_TEST_ASSETS}/query.sql"]},
		"item":{"script":"${NYAN_TEST_ASSETS}/main.js","paramCheck":"$NYAN_TEST_CHECK","outCheck":"${NYAN_TEST_ASSETS}/out.js","description":"${NYAN_TEST_ASSETS}","runtime":{"capabilities":["sql"],"sqlFiles":["${NYAN_TEST_ASSETS}/allowed.sql"]}},
		"literal":{"script":"${NYAN_TEST_LITERAL}"},
		"public":{"type":"public","path":"${NYAN_TEST_ASSETS}/public"}
	}`)
	loaded, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	definitions := loaded.Snapshot.Definitions
	item := definitions["sub/item"]
	paths := map[string][2]string{
		"script":     {item.Script, filepath.Join(assets, "main.js")},
		"paramCheck": {item.ParamCheck, filepath.Join(dir, "sub", "checks", "input.js")},
		"outCheck":   {item.OutCheck, filepath.Join(assets, "out.js")},
		"public":     {definitions["sub/public"].Path, filepath.Join(assets, "public")},
		"literal":    {definitions["sub/literal"].Script, filepath.Join(dir, "sub", "${NYAN_TEST_SECOND}.js")},
	}
	paths["sql"] = [2]string{definitions["sub/sqlAPI"].SQL[0], filepath.Join(assets, "query.sql")}
	paths["runtime.sqlFiles"] = [2]string{item.Runtime.SQLFiles[0], filepath.Join(assets, "allowed.sql")}
	for name, pair := range paths {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", name, pair[0], pair[1])
		}
	}
	if item.Description != "${NYAN_TEST_ASSETS}" {
		t.Fatal("non-path setting was expanded")
	}
}

func TestConfigurationEnvironmentConfigPaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NYAN_TEST_CONFIG_DIR", "files")
	var cfg Config
	if err := json.Unmarshal([]byte(`{
		"certPath":"${NYAN_TEST_CONFIG_DIR}/cert.pem",
		"keyPath":"$NYAN_TEST_CONFIG_DIR/key.pem",
		"javascript_include":["${NYAN_TEST_CONFIG_DIR}/common.js"],
		"log":{"Filename":"${NYAN_TEST_CONFIG_DIR}/service.log"},
		"DBType":"sqlite","DBName":"${NYAN_TEST_CONFIG_DIR}/data.sqlite",
		"name":"${NYAN_TEST_CONFIG_DIR}"
	}`), &cfg); err != nil {
		t.Fatal(err)
	}
	adjustPaths(dir, &cfg)
	paths := map[string][2]string{
		"cert":     {cfg.CertPath, filepath.Join(dir, "files", "cert.pem")},
		"key":      {cfg.KeyPath, filepath.Join(dir, "files", "key.pem")},
		"include":  {cfg.JavascriptInclude[0], filepath.Join(dir, "files", "common.js")},
		"log":      {cfg.Log.Filename, filepath.Join(dir, "files", "service.log")},
		"database": {cfg.DBName, filepath.Join(dir, "files", "data.sqlite")},
	}
	for name, pair := range paths {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", name, pair[0], pair[1])
		}
	}
	if cfg.Name != "${NYAN_TEST_CONFIG_DIR}" {
		t.Fatal("non-path setting was expanded")
	}
}

func TestConfigurationEnvironmentRejectsBlankChecks(t *testing.T) {
	for _, field := range []string{"paramCheck", "paramcheck", "check", "outCheck", "outcheck"} {
		for _, value := range []string{`""`, `"  "`, `null`, `false`, `0`, `[]`, `{}`, `"${NYAN_TEST_EMPTY_CHECK}"`, `"$NYAN_TEST_EMPTY_CHECK"`} {
			for _, unset := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/unset=%t", field, value, unset), func(t *testing.T) {
					t.Setenv("NYAN_TEST_EMPTY_CHECK", "")
					if unset {
						if err := os.Unsetenv("NYAN_TEST_EMPTY_CHECK"); err != nil {
							t.Fatal(err)
						}
					}
					dir := t.TempDir()
					rootPath := filepath.Join(dir, "api.json")
					writeTestFile(t, rootPath, `{"sub":{"type":"include","path":"child.json"}}`)
					writeTestFile(t, filepath.Join(dir, "child.json"), `{"item":{"script":"main.js","`+field+`":`+value+`}}`)
					if _, err := loadAPIConfigFile(rootPath); err == nil || !strings.Contains(err.Error(), field) {
						t.Fatalf("invalid check accepted or error lost field: %v", err)
					}
				})
			}
		}
	}
}

func TestConfigurationEnvironmentParamCheckHTTP(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	check := filepath.Join(dir, "input.js")
	writeTestFile(t, check, `({success:false,status:403,result:{message:"env-check"}});`)
	t.Setenv("NYAN_TEST_HTTP_CHECK", check)
	rootPath := filepath.Join(dir, "api.json")
	writeTestFile(t, rootPath, `{"item":{"script":"missing-body.js","paramCheck":"${NYAN_TEST_HTTP_CHECK}"}}`)
	loaded, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	setTestAPISnapshot(t, loaded.Snapshot)
	request := httptest.NewRequest(http.MethodGet, "/item", nil)
	response := httptest.NewRecorder()
	handleRequest(response, request)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "env-check") {
		t.Fatalf("check did not run: HTTP %d %s", response.Code, response.Body.String())
	}
	if err := os.Remove(check); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handleRequest(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("missing check did not fail: HTTP %d %s", response.Code, response.Body.String())
	}
}

func TestConfigurationEnvironmentParamCheckReload(t *testing.T) {
	t.Setenv("NYAN_TEST_EMPTY_CHECK", "")
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "api.json")
	writeTestFile(t, rootPath, `{"item":{"description":"active"}}`)
	initial, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, rootPath, `{"item":{"paramCheck":"${NYAN_TEST_EMPTY_CHECK}"}}`)
	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err == nil || reloaded || currentAPISnapshot() != initial.Snapshot {
		t.Fatalf("invalid check replaced active snapshot: reload=%t err=%v", reloaded, err)
	}
	writeTestFile(t, rootPath, `{"item":{"paramCheck":"check.js"}}`)
	_, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("recovery failed: reload=%t err=%v", reloaded, err)
	}
}

func TestConfigurationEnvironmentOutCheckHTTP(t *testing.T) {
	resetJavascriptInclude(t)
	setTestSQLiteDB(t)
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "body.js"), `({status:200,body:"body-result",result:"body-result"});`)
	check := filepath.Join(dir, "output.js")
	writeTestFile(t, check, `({success:false,status:403,result:{message:"env-check"}});`)
	t.Setenv("NYAN_TEST_HTTP_CHECK", check)
	rootPath := filepath.Join(dir, "api.json")
	writeTestFile(t, rootPath, `{"item":{"script":"body.js","outCheck":"${NYAN_TEST_HTTP_CHECK}"}}`)
	loaded, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	setTestAPISnapshot(t, loaded.Snapshot)
	request := httptest.NewRequest(http.MethodGet, "/item", nil)
	response := httptest.NewRecorder()
	handleRequest(response, request)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "env-check") {
		t.Fatalf("check did not run: HTTP %d %s", response.Code, response.Body.String())
	}
	if err := os.Remove(check); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handleRequest(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("missing check did not fail: HTTP %d %s", response.Code, response.Body.String())
	}
}

func TestConfigurationEnvironmentOutCheckReload(t *testing.T) {
	t.Setenv("NYAN_TEST_EMPTY_CHECK", "")
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "api.json")
	writeTestFile(t, rootPath, `{"item":{"description":"active"}}`)
	initial, err := loadAPIConfigFile(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	setTestAPISnapshot(t, initial.Snapshot)
	writeTestFile(t, rootPath, `{"item":{"outCheck":"${NYAN_TEST_EMPTY_CHECK}"}}`)
	observed, reloaded, err := reloadAPIConfigGraphIfChanged(rootPath, initial.Snapshot.Files)
	if err == nil || reloaded || currentAPISnapshot() != initial.Snapshot {
		t.Fatalf("invalid check replaced active snapshot: reload=%t err=%v", reloaded, err)
	}
	writeTestFile(t, rootPath, `{"item":{"outCheck":"check.js"}}`)
	_, reloaded, err = reloadAPIConfigGraphIfChanged(rootPath, observed)
	if err != nil || !reloaded {
		t.Fatalf("recovery failed: reload=%t err=%v", reloaded, err)
	}
}

func TestConfigurationCheckPathCompatibility(t *testing.T) {
	t.Setenv("NYAN_TEST_RELATIVE_CHECK", "checks/permission.js")
	t.Setenv("NYAN_TEST_EMPTY_PREFIX", "")
	for _, field := range []string{"paramCheck", "paramcheck", "check", "outCheck", "outcheck"} {
		t.Run(field, func(t *testing.T) {
			dir := t.TempDir()
			rootPath := filepath.Join(dir, "api.json")
			for _, value := range []string{"checks/permission.js", "${NYAN_TEST_RELATIVE_CHECK}", "${NYAN_TEST_EMPTY_PREFIX}/checks/permission.js"} {
				writeTestFile(t, rootPath, `{"item":{"script":"body.js","`+field+`":`+fmt.Sprintf("%q", value)+`}}`)
				loaded, err := loadAPIConfigFile(rootPath)
				if err != nil {
					t.Fatalf("valid check rejected: %v", err)
				}
				entry := loaded.Snapshot.Definitions["item"]
				got := entry.ParamCheck
				if field == "outCheck" || field == "outcheck" {
					got = entry.OutCheck
				}
				want := filepath.Join(dir, "checks", "permission.js")
				if strings.Contains(value, "EMPTY_PREFIX") {
					want = filepath.FromSlash("/checks/permission.js")
					if !filepath.IsAbs(want) {
						want = filepath.Join(dir, want)
					}
				}
				if got != want {
					t.Fatalf("check path=%q want=%q", got, want)
				}
			}
			// Omission is the supported way to disable either check.
			writeTestFile(t, rootPath, `{"item":{"script":"body.js"}}`)
			if _, err := loadAPIConfigFile(rootPath); err != nil {
				t.Fatalf("omitted checks rejected: %v", err)
			}
		})
	}
	for _, definition := range []string{
		`{"paramCheck":"good.js","paramcheck":""}`,
		`{"paramCheck":"good.js","check":null}`,
		`{"outCheck":"good.js","outcheck":"${NYAN_TEST_EMPTY_PREFIX}"}`,
	} {
		dir := t.TempDir()
		rootPath := filepath.Join(dir, "api.json")
		writeTestFile(t, rootPath, `{"item":`+definition+`}`)
		if _, err := loadAPIConfigFile(rootPath); err == nil {
			t.Fatal("empty alias was hidden by a valid primary field")
		}
	}
}

func TestTLSPathConfiguration(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"cert.pem", "key.pem"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("existence check fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NYAN_TEST_TLS_CERT", "cert.pem")
	t.Setenv("NYAN_TEST_TLS_KEY", "key.pem")
	t.Setenv("NYAN_TEST_TLS_BLANK", "")
	t.Setenv("NYAN_TEST_TLS_UNSET", "")
	if err := os.Unsetenv("NYAN_TEST_TLS_UNSET"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, config       string
		wantTLS, wantError bool
	}{
		{"omitted", `{}`, false, false},
		{"empty", `{"certPath":"","keyPath":""}`, false, false},
		{"null", `{"certPath":null,"keyPath":null}`, false, false},
		{"empty environment", `{"certPath":"${NYAN_TEST_TLS_BLANK}","keyPath":"$NYAN_TEST_TLS_BLANK"}`, false, false},
		{"unset environment", `{"certPath":"${NYAN_TEST_TLS_UNSET}","keyPath":"$NYAN_TEST_TLS_UNSET"}`, false, false},
		{"relative pair", `{"certPath":"cert.pem","keyPath":"key.pem"}`, true, false},
		{"environment pair", `{"certPath":"${NYAN_TEST_TLS_CERT}","keyPath":"$NYAN_TEST_TLS_KEY"}`, true, false},
		{"cert only", `{"certPath":"cert.pem"}`, false, true},
		{"key only", `{"keyPath":"key.pem"}`, false, true},
		{"empty key", `{"certPath":"cert.pem","keyPath":""}`, false, true},
		{"empty cert", `{"certPath":"","keyPath":"key.pem"}`, false, true},
		{"environment key empty", `{"certPath":"${NYAN_TEST_TLS_CERT}","keyPath":"${NYAN_TEST_TLS_UNSET}"}`, false, true},
		{"environment cert empty", `{"certPath":"${NYAN_TEST_TLS_UNSET}","keyPath":"${NYAN_TEST_TLS_KEY}"}`, false, true},
		{"missing cert", `{"certPath":"missing.pem","keyPath":"key.pem"}`, false, true},
		{"missing key", `{"certPath":"cert.pem","keyPath":"missing.pem"}`, false, true},
		{"both missing", `{"certPath":"missing-cert.pem","keyPath":"missing-key.pem"}`, false, true},
		{"directory", `{"certPath":".","keyPath":"key.pem"}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			if err := json.Unmarshal([]byte(tc.config), &cfg); err != nil {
				t.Fatal(err)
			}
			adjustPaths(dir, &cfg)
			err := validateTLSPaths(cfg.CertPath, cfg.KeyPath)
			if (err != nil) != tc.wantError {
				t.Fatalf("error=%v wantError=%t", err, tc.wantError)
			}
			if err == nil && (cfg.CertPath != "" && cfg.KeyPath != "") != tc.wantTLS {
				t.Fatal("wrong HTTP/HTTPS selection")
			}
		})
	}
}

// Run main in a subprocess so a fatal configuration error cannot end the test runner.
func TestTLSStartupCommandHelper(t *testing.T) {
	if os.Getenv("NYAN_TLS_STARTUP_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			main()
			os.Exit(0)
		}
	}
	os.Exit(2)
}

func TestTLSInvalidPathsStopStartup(t *testing.T) {
	for _, fields := range []string{
		`"certPath":"cert.pem"`,
		`"keyPath":"key.pem"`,
		`"certPath":"cert.pem","keyPath":"${NYAN_TEST_TLS_STARTUP_EMPTY}"`,
		`"certPath":"missing.pem","keyPath":"key.pem"`,
		`"certPath":"cert.pem","keyPath":"missing.pem"`,
	} {
		t.Run(fields, func(t *testing.T) {
			t.Setenv("NYAN_TEST_TLS_STARTUP_EMPTY", "")
			dir := t.TempDir()
			configPath, apiPath := filepath.Join(dir, "config.json"), filepath.Join(dir, "api.json")
			for name, body := range map[string]string{
				"cert.pem": "existence check fixture", "key.pem": "existence check fixture",
				"api.json": `{}`, "config.json": `{"Port":8080,"log":{"EnableLogging":false},` + fields + `}`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTLSStartupCommandHelper$", "--", "--config", configPath, "--api", apiPath)
			cmd.Env = append(os.Environ(), "NYAN_TLS_STARTUP_HELPER=1")
			output, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil || !strings.Contains(string(output), "tls_config_invalid") {
				t.Fatalf("startup did not reject invalid TLS: err=%v output=%s", err, output)
			}
			if strings.Contains(string(output), "http_server_starting") || strings.Contains(string(output), "api_config_loaded") {
				t.Fatalf("runtime started before TLS validation: %s", output)
			}
		})
	}
}

func TestNyanGetRequestHeaders(t *testing.T) {
	for _, cloned := range []bool{false, true} {
		for _, restricted := range []bool{false, true} {
			t.Run(fmt.Sprintf("cloned=%t/restricted=%t", cloned, restricted), func(t *testing.T) {
				r := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
				r.Header.Set("Authorization", "Bearer example")
				r.Header.Add("X-Values", "first")
				r.Header.Add("X-Values", "second,third")
				r.Header.Set("X-Empty", "")
				request := newScriptHTTPRequestContext(r, nil)
				if cloned {
					request = cloneJSONCompatibleValue(request).(map[string]interface{})
				}
				before, _ := json.Marshal(request)
				vm := goja.New()
				registerNyanFuncs(vm, nil, map[string]interface{}{"nyan_request": request}, nil)
				if restricted {
					restrictNyanRuntimeCapabilities(vm, nil)
				}
				_, err := vm.RunString(`
const first = nyanGetRequestHeaders();
if (first.Authorization !== "Bearer example" || first["X-Values"] !== "first,second,third" || first["X-Empty"] !== "") throw new Error("incorrect headers");
if (Object.keys(first).length !== 3 || "authorization" in first || "Host" in first) throw new Error("extra headers");
first.Authorization = "changed";
delete first["X-Values"];
first.Injected = "value";
const second = nyanGetRequestHeaders();
if (second === first || second.Authorization !== "Bearer example" || second["X-Values"] !== "first,second,third" || "Injected" in second) throw new Error("copies not independent");
if (nyanRequest.headers.authorization !== "Bearer example" || !Array.isArray(nyanRequest.headers["X-Values"]) || nyanRequest.headers["X-Values"].length !== 2) throw new Error("original headers changed");
`)
				if err != nil {
					t.Fatal(err)
				}
				after, _ := json.Marshal(request)
				if string(before) != string(after) {
					t.Fatal("request context changed")
				}
			})
		}
	}
	for _, request := range []map[string]interface{}{nil, newScriptHTTPRequestContext(httptest.NewRequest(http.MethodGet, "/", nil), nil)} {
		vm := goja.New()
		registerNyanFuncs(vm, nil, map[string]interface{}{"nyan_request": request}, nil)
		value, err := vm.RunString(`const headers = nyanGetRequestHeaders(); headers.Test = "changed"; JSON.stringify(nyanGetRequestHeaders());`)
		if err != nil || value.String() != "{}" {
			t.Fatalf("empty headers: value=%v err=%v", value, err)
		}
	}
}

func TestSQLServerParameterConversion(t *testing.T) {
	old := dbType
	t.Cleanup(func() { dbType = old })
	dbType = "sqlserver"
	const source = `SELECT id, name FROM dbo.customers
WHERE id IN (/*ids*/1)
  AND name = /*name*/'sample';`
	for _, tc := range []struct {
		ids       []int
		clause    string
		nameParam string
		args      []any
	}{
		{[]int{}, "NULL", "@p1", []any{"山田"}},
		{[]int{10}, "@p1", "@p2", []any{10, "山田"}},
		{[]int{10, 20}, "@p1,@p2", "@p3", []any{10, 20, "山田"}},
	} {
		params := map[string]any{"ids": tc.ids, "name": "山田"}
		want := "SELECT id, name FROM dbo.customers\nWHERE id IN (" + tc.clause + ")\n  AND name = " + tc.nameParam + ";"
		got, args, err := prepareQueryWithParams(source, params)
		if err != nil || got != want || !reflect.DeepEqual(args, tc.args) {
			t.Fatalf("ids=%v: SQL=%q 引数=%#v err=%v", tc.ids, got, args, err)
		}
	}

	const quoted = `SELECT price$usd$, 'a''/*str*/1', "id""/*quoted*/2", [a]]/*identifier*/3],
-- /*line*/4 /*IF ignored != null*/
/* 外側 /* 内側 */ /*comment*/5 */ `
	const conditional = `/*value*/1, /*value*/1, /*missing*/0, /*nullable*/NULL
/*BEGIN*/ WHERE /*IF enabled != null*/ AND id IN (/*ids*/1) /*END*/ /*END*/`
	for _, enabled := range []bool{true, false} {
		params := map[string]any{"value": "O'Reilly", "nullable": nil, "ids": []int{2, 4}}
		wantSQL, wantArgs := "@p1, @p2, @p3, @p4", []any{"O'Reilly", "O'Reilly", nil, nil}
		if enabled {
			params["enabled"] = 1
			wantSQL += " WHERE id IN (@p5,@p6)"
			wantArgs = append(wantArgs, 2, 4)
		}
		processed := processConditionals(processWhereBlock(quoted+conditional, params), params)
		got, args, err := prepareQueryWithParams(processed, params)
		if err != nil || !strings.HasPrefix(got, quoted) || strings.Join(strings.Fields(strings.TrimPrefix(got, quoted)), " ") != wantSQL || !reflect.DeepEqual(args, wantArgs) {
			t.Fatalf("enabled=%t: SQL=%q 引数=%#v err=%v", enabled, got, args, err)
		}
	}
	schema := generateSQLInputSchemaFromSources([]string{quoted + strings.TrimPrefix(source, "SELECT ")})
	wantSchema := map[string]any{"type": "object", "additionalProperties": true, "required": []string{"ids", "name"}, "properties": map[string]any{
		"ids":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "examples": []any{[]any{int64(1)}}},
		"name": map[string]any{"type": "string", "examples": []any{"sample"}},
	}}
	if !reflect.DeepEqual(schema, wantSchema) {
		t.Fatalf("入力スキーマ=%#v", schema)
	}
}

func TestSQLServerParameterBoundary(t *testing.T) {
	old := dbType
	t.Cleanup(func() { dbType = old })
	dbType = "sqlserver"
	const source = `SELECT 1 WHERE 1 IN (/*ids*/1) AND 2 IN (/*empty*/1) /*IF enabled != null*/ AND 3 = /*name*/'secret-default' /*END*/`
	for _, tc := range []struct {
		ids     int
		enabled bool
		total   int
	}{
		{2097, false, 2097}, {2098, false, 2098}, {2099, false, 2099}, {2097, true, 2098}, {2098, true, 2099}, {2100, true, 2101},
	} {
		params := map[string]any{"ids": make([]int, tc.ids), "empty": []any{}, "name": "private-value"}
		if tc.enabled {
			params["enabled"] = 1
		}
		got, args, err := prepareQueryWithParams(processConditionals(processWhereBlock(source, params), params), params)
		if tc.total > 2098 {
			wantErr := fmt.Sprintf("SQL Serverのパラメータ数が上限2098件を超えています（必要%d件）", tc.total)
			if err == nil || err.Error() != wantErr || got != "" || args != nil {
				t.Fatalf("%+v: 拒否時のSQL長=%d 引数数=%d err=%v", tc, len(got), len(args), err)
			}
			continue
		}
		if err != nil || len(args) != tc.total || strings.Count(got, "@p") != tc.total || !strings.Contains(got, "2 IN (NULL)") || !strings.Contains(got, fmt.Sprintf("@p%d", tc.total)) {
			t.Fatalf("%+v: 記号数=%d 引数数=%d err=%v", tc, strings.Count(got, "@p"), len(args), err)
		}
	}
}

func TestR04ExistingDialects(t *testing.T) {
	old := dbType
	t.Cleanup(func() { dbType = old })
	const source = `SELECT /*bytes*/'b', /*raw*/'r', /*obj*/NULL, /*record*/NULL, /*x*/0, /*unset*/0 WHERE id IN (/*ids*/1) AND id IN (/*ids*/1)`
	ids := make([]int32, 1050)
	for i := range ids {
		ids[i] = int32(i + 1)
	}
	params := map[string]any{"bytes": []byte("a"), "raw": json.RawMessage(`[1]`), "obj": map[string]int{"x": 1}, "record": struct{ N int }{2}, "x": int64(42), "ids": ids}
	wantArgs := []any{"a", "[1]", `{"x":1}`, `{"N":2}`, int64(42), nil}
	for j := 0; j < 2; j++ {
		for _, v := range ids {
			wantArgs = append(wantArgs, v)
		}
	}
	for _, dialect := range []string{"mysql", "postgres", "sqlite3", "duckdb"} {
		t.Run(dialect, func(t *testing.T) {
			dbType = dialect
			marks := make([]string, len(wantArgs))
			for i := range marks {
				marks[i] = "?"
				if dialect == "postgres" {
					marks[i] = "$" + strconv.Itoa(i+1)
				}
			}
			wantSQL := "SELECT " + strings.Join(marks[:6], ", ") + " WHERE id IN (" + strings.Join(marks[6:6+len(ids)], ",") + ") AND id IN (" + strings.Join(marks[6+len(ids):], ",") + ")"
			got, args, err := prepareQueryWithParams(source, params)
			if err != nil || got != wantSQL || !reflect.DeepEqual(args, wantArgs) {
				t.Fatalf("既存方言のSQL一致=%t 引数一致=%t 個数=%d err=%v", got == wantSQL, reflect.DeepEqual(args, wantArgs), len(args), err)
			}
		})
	}
}

// SQLiteに委譲する直前で呼び出しを記録する。ROLLBACKでDBから消える操作も区別できる。
type r04SQLCall struct {
	method string
	args   int
}
type r04SQLiteConnector struct {
	intColumns bool // SQL ServerのINT列を返す射影試験でのみ指定
	path       string
	calls      []r04SQLCall
}

func (c *r04SQLiteConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }
func (c *r04SQLiteConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.path)
	if err != nil {
		return nil, err
	}
	return &r04SQLiteConn{conn.(*sqlite3.SQLiteConn), c}, nil
}

type r04SQLiteConn struct {
	*sqlite3.SQLiteConn
	recorder *r04SQLiteConnector
}

func (c *r04SQLiteConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.recorder.calls = append(c.recorder.calls, r04SQLCall{"Query", len(args)})
	rows, err := c.SQLiteConn.QueryContext(ctx, q, args)
	if err == nil && c.recorder.intColumns {
		return r06SQLiteIntRows{rows}, nil
	}
	return rows, err
}
func (c *r04SQLiteConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.recorder.calls = append(c.recorder.calls, r04SQLCall{"Exec", len(args)})
	return c.SQLiteConn.ExecContext(ctx, q, args)
}

func TestSQLServerParameterLimitAcrossRoutes(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	recorder := &r04SQLiteConnector{path: filepath.Join(dir, "test.db")}
	database := sql.OpenDB(recorder)
	database.SetMaxOpenConns(1)
	oldDB, oldType := db, dbType
	db, dbType = database, "sqlserver"
	t.Cleanup(func() {
		db, dbType = oldDB, oldType
		database.Close()
	})
	reader, err := sql.Open("sqlite3", recorder.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := database.Exec("CREATE TABLE saved (value INTEGER)"); err != nil {
		t.Fatal(err)
	}

	insert, over := filepath.Join(dir, "insert.sql"), filepath.Join(dir, "over.sql")
	writeTestFile(t, insert, `INSERT INTO saved SELECT 1 WHERE 0 IN (/*ids*/1)`)
	ids := make([]int, 2098)
	newParams := func() map[string]any { return map[string]any{"ids": ids, "tag": "private-value"} }
	payload, err := json.Marshal(newParams())
	if err != nil {
		t.Fatal(err)
	}
	const wantErr = "SQL Serverのパラメータ数が上限2098件を超えています（必要2099件）"
	for _, query := range []string{"SELECT value FROM saved", "INSERT INTO saved SELECT 2"} {
		writeTestFile(t, over, query+` WHERE 0 IN (/*ids*/1) AND /*tag*/'private-default' IS NOT NULL`)
		snapshot := newAPIConfigSnapshot(map[string]APIConfig{
			"both": {SQL: []string{insert, over}}, "last": {SQL: []string{over}},
		}, filepath.Join(dir, "api.json"), [32]byte{})
		for _, route := range []string{"HTTP", "JSON-RPC", "内部API", "nyanRunSQL", "nyanCallMe", "MCP-HTTP", "MCP-stdio"} {
			t.Run(strings.Fields(query)[0]+"/"+route, func(t *testing.T) {
				recorder.calls = nil
				switch route {
				case "HTTP", "JSON-RPC":
					path, body := "/both", string(payload)
					if route == "JSON-RPC" {
						path, body = "/nyan-rpc", `{"jsonrpc":"2.0","id":7,"method":"both","params":`+body+"}"
					}
					req := httptest.NewRequest("POST", path, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					if route == "HTTP" {
						handleRequestWithSnapshot(snapshot, rec, req)
					} else {
						handleJSONRPCWithSnapshot(snapshot, rec, req)
					}
					result := decodeTestJSONObject(t, rec.Body.Bytes())
					detail, ok := result["error"].(map[string]any)
					if rec.Code != 400 || !ok {
						t.Fatalf("エラー応答=%s", rec.Body.String())
					}
					if route == "HTTP" && detail["message"] != wantErr || route == "JSON-RPC" && (detail["code"] != float64(-32602) || detail["data"] != wantErr || result["id"] != float64(7)) {
						t.Fatalf("応答=%s", rec.Body.String())
					}
				case "内部API":
					_, err := executeSQLAPIInExecution(context.Background(), "both", []string{insert, over}, newParams(), nil)
					if err == nil || err.Error() != wantErr {
						t.Fatalf("内部API err=%v", err)
					}
				case "nyanRunSQL", "nyanCallMe":
					call := fmt.Sprintf("nyanRunSQL(%q, nyanAllParams)", over)
					if route == "nyanCallMe" {
						call = `nyanCallMe({api:"last", ids:nyanAllParams.ids, tag:nyanAllParams.tag})`
					}
					script := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q, nyanAllParams);
try { %s; } catch(e) { nyanAllParams.caught=String(e); }
({success:true,status:200});`, insert, call))
					params := newParams()
					_, err := runScriptWithSnapshot(snapshot, []string{script}, params)
					if params["caught"] != wantErr || err == nil || !strings.Contains(err.Error(), wantErr) {
						t.Fatalf("捕捉した例外=%v 実行エラー=%v", params["caught"], err)
					}
				case "MCP-HTTP", "MCP-stdio":
					server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "both"}}}
					message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"both","arguments":` + string(payload) + "}}"
					var reply map[string]any
					if route == "MCP-HTTP" {
						rec := performTestMCPRequest(t, snapshot, server, message, "")
						reply = decodeTestJSONObject(t, rec.Body.Bytes())
					} else {
						state := mcpStdioReady
						reply, _ = handleMCPStdioMessage(snapshot, "mcp", server, &state, []byte(message))
					}
					result, ok := reply["result"].(map[string]any)
					if !ok || result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "Tool execution failed") {
						t.Fatalf("MCP応答=%v", reply)
					}
				}
				if !reflect.DeepEqual(recorder.calls, []r04SQLCall{{"Exec", 2098}}) {
					t.Fatalf("ドライバに届いた呼び出し=%v", recorder.calls)
				}
				var count int
				if err := reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&count); err != nil || count != 0 {
					t.Fatalf("別接続での残存行=%d err=%v", count, err)
				}
			})
		}
	}
	// 1回ずつ上限ちょうどの2文。トランザクション全体では合計4,196件になる。
	recorder.calls = nil
	_, err = executeSQLAPI("both", []string{insert, insert}, newParams())
	if err != nil || !reflect.DeepEqual(recorder.calls, []r04SQLCall{{"Exec", 2098}, {"Exec", 2098}}) {
		t.Fatalf("連続実行=%v err=%v", recorder.calls, err)
	}
	var count int
	if err := reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&count); err != nil || count != 2 {
		t.Fatalf("コミット行=%d err=%v", count, err)
	}
}

func sqlServerTestConfig() Config {
	return Config{DatabaseType: "sqlserver", DBHost: "127.0.0.1", DBUsername: "fixture-user", DBPassword: "fixture-value", DBName: "fixture-db"}
}

func TestSQLServerConnectionSettings(t *testing.T) {
	cfg := sqlServerTestConfig()
	cfg.DBHost = "2001:db8::1"
	cfg.DBPassword = "  日本語@/;:&%?#'  "
	cfg.DBUsername = "試験@user"
	cfg.DBName = "DB;encrypt=false"
	p, err := sqlServerParams(cfg)
	if err != nil || p.Port != 1433 || p.Host != cfg.DBHost || p.User != cfg.DBUsername || p.Password != cfg.DBPassword || p.Database != cfg.DBName || p.Encryption != msdsn.EncryptionRequired || p.TrustServerCertificate || p.TLSConfig.InsecureSkipVerify || p.TLSConfig.ServerName != cfg.DBHost || p.TLSConfig.RootCAs != nil || !reflect.DeepEqual(p.Protocols, []string{"tcp"}) || p.LogFlags != 0 {
		t.Fatal("既定値・IPv6・特殊文字・TLS設定が一致しません")
	}
	cfg.DBPasswordEnv = "NYAN_TEST_SQLSERVER_PASSWORD"
	t.Setenv(cfg.DBPasswordEnv, "")
	if _, err := sqlServerParams(cfg); err == nil {
		t.Fatal("空の環境変数でフォールバックしました")
	}
	os.Unsetenv(cfg.DBPasswordEnv)
	if _, err := sqlServerParams(cfg); err == nil {
		t.Fatal("未設定の環境変数でフォールバックしました")
	}
	t.Setenv(cfg.DBPasswordEnv, "  env-value  ")
	cfg.DBPort = "11433"
	cfg.DBTrustServerCertificate = true
	p, err = sqlServerParams(cfg)
	if err != nil || p.Password != "  env-value  " || p.Port != 11433 || !p.TLSConfig.InsecureSkipVerify || p.Encryption != msdsn.EncryptionRequired {
		t.Fatal("環境変数優先・明示設定が一致しません")
	}
	for _, bad := range []string{"0", "65536", "named", "-1"} {
		cfg.DBPort = bad
		if _, err := sqlServerParams(cfg); err == nil {
			t.Fatal("不正ポートを受理しました")
		}
	}
	cfg = sqlServerTestConfig()
	cfg.DBUsername = `DOMAIN\user`
	if _, err := sqlServerParams(cfg); err == nil {
		t.Fatal("統合認証用のユーザー形式を受理しました")
	}
	cfg = sqlServerTestConfig()
	t.Setenv("NYAN_TEST_CA_PATH", "")
	cfg.DBCAFile = "${NYAN_TEST_CA_PATH}"
	if err := adjustPaths(t.TempDir(), &cfg); err == nil {
		t.Fatal("CA指定が空に展開されました")
	}

	oldType := dbType
	t.Cleanup(func() { dbType = oldType })
	for _, kind := range []string{"sqlite", "duckdb"} {
		cfg = Config{DatabaseType: kind, DBName: filepath.Join(t.TempDir(), "test.db"), DBPasswordEnv: "NYAN_ABSENT", DBCAFile: "missing"}
		pool, err := connectDB(cfg)
		if err != nil {
			t.Fatal(err)
		}
		pool.Close()
		if kind == "sqlite" && dbType != "sqlite3" || kind == "duckdb" && dbType != "duckdb" {
			t.Fatal("既存のドライバ名が変化しました")
		}
	}
}

// 実行ごとに試験CAとサーバー証明書を生成し、秘密鍵はメモリ内だけで扱う。
func sqlServerTestCertificates(t *testing.T, expired bool) (tls.Certificate, string) {
	t.Helper()
	now := time.Now()
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	caKey, key := newKey(), newKey()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "NyanQL test CA"}, NotBefore: now.Add(-48 * time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "fixture"}, NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	if expired {
		leaf.NotAfter = now.Add(-time.Hour)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	writeTestFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})))
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, path
}

func TestSQLServerAdditionalCA(t *testing.T) {
	cfg := sqlServerTestConfig()
	cert, path := sqlServerTestCertificates(t, false)
	cfg.DBCAFile = filepath.Base(path)
	if err := adjustPaths(filepath.Dir(path), &cfg); err != nil || cfg.DBCAFile != path {
		t.Fatal("CAの相対パス解決に失敗")
	}
	p, err := sqlServerParams(cfg)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	bytesCA, err := os.ReadFile(path)
	if err != nil || !roots.AppendCertsFromPEM(bytesCA) || !roots.Equal(p.TLSConfig.RootCAs) {
		t.Fatal("システムルートへのCA追加に失敗")
	}
	cfg.DBCAFile = filepath.Join(t.TempDir(), "bad.pem")
	for _, data := range []string{"", "not a PEM", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))} {
		writeTestFile(t, cfg.DBCAFile, data)
		if _, err := sqlServerParams(cfg); err == nil {
			t.Fatal("無効なCAを受理しました")
		}
	}
	cfg.DBCAFile += ".missing"
	if _, err := sqlServerParams(cfg); err == nil {
		t.Fatal("存在しないCAを受理しました")
	}
}

// 模擬サーバーはTLSハンドシェイクのみTDSパケットで包む。ログイン内容・SQL値は記録しない。
func readSQLServerTestPacket(r io.Reader) (byte, []byte, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint16(header[2:])) - len(header)
	if n < 0 {
		return 0, nil, errors.New("試験パケット長が不正です")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return header[0], b, err
}
func writeSQLServerTestPacket(w io.Writer, kind byte, data []byte) error {
	h := []byte{kind, 1, 0, 0, 0, 0, 1, 0}
	binary.BigEndian.PutUint16(h[2:], uint16(len(data)+len(h)))
	_, err := w.Write(append(h, data...))
	return err
}

type sqlServerTestTLS struct {
	net.Conn
	handshake bool
	pending   []byte
}

func (c *sqlServerTestTLS) Read(b []byte) (int, error) {
	if !c.handshake {
		return c.Conn.Read(b)
	}
	if len(c.pending) == 0 {
		_, p, err := readSQLServerTestPacket(c.Conn)
		if err != nil {
			return 0, err
		}
		c.pending = p
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}
func (c *sqlServerTestTLS) Write(b []byte) (int, error) {
	if !c.handshake {
		return c.Conn.Write(b)
	}
	if err := writeSQLServerTestPacket(c.Conn, 4, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// 指定段階まで実際の固定ドライバと通信する。無応答時も相手が切断したことを観測する。
func serveSQLServerTestConn(raw net.Conn, cert tls.Certificate, stall string, entered chan<- string) error {
	return serveSQLServerTestSession(raw, cert, stall, entered, nil)
}

// ログイン成功後だけを差し替える。TLS、ログイン、試験側のソケット期限は既存試験と共通。
func serveSQLServerTestSession(raw net.Conn, cert tls.Certificate, stall string, entered chan<- string, session func(net.Conn) error) error {
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(4 * time.Second)) // 試験自体の打ち切り
	wait := func(stage string) error {
		entered <- stage
		_, err := io.Copy(io.Discard, raw)
		return err
	}
	kind, _, err := readSQLServerTestPacket(raw)
	if err != nil || kind != 0x12 {
		return fmt.Errorf("preloginの読取に失敗 (%v)", err)
	}
	if stall == "prelogin" {
		return wait(stall)
	}
	if err := writeSQLServerTestPacket(raw, 4, []byte{1, 0, 6, 0, 1, 0xff, 1}); err != nil {
		return err
	}
	if stall == "TLS" {
		if kind, _, err := readSQLServerTestPacket(raw); err != nil || kind != 0x12 {
			return errors.New("ClientHelloの読取に失敗")
		}
		return wait(stall)
	}
	framed := &sqlServerTestTLS{Conn: raw, handshake: true}
	secure := tls.Server(framed, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12})
	if err := secure.Handshake(); err != nil {
		return err
	}
	framed.handshake = false
	if kind, _, err := readSQLServerTestPacket(secure); err != nil || kind != 0x10 {
		return errors.New("LOGIN7の読取に失敗")
	}
	if stall == "login" {
		return wait(stall)
	}
	done := make([]byte, 13)
	done[0] = 0xfd
	ack := []byte{0xad, 10, 0, 1, 0x74, 0, 0, 4, 0, 0, 0, 0, 1}
	if err := writeSQLServerTestPacket(secure, 4, append(ack, done...)); err != nil {
		return err
	}
	if session != nil {
		return session(secure)
	}
	for {
		kind, _, err := readSQLServerTestPacket(secure)
		if err != nil {
			return err
		}
		if kind != 1 {
			return fmt.Errorf("試験用Pingのパケット種別が不正 %d", kind)
		}
		if stall == "Ping" {
			return wait(stall)
		}
		if err := writeSQLServerTestPacket(secure, 4, done); err != nil {
			return err
		}
	}
}

func startSQLServerTestListener(t *testing.T) (net.Listener, Config) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	cfg := sqlServerTestConfig()
	cfg.DBPort = strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	return l, cfg
}
func acceptSQLServerTestConn(l net.Listener, cert tls.Certificate, stall string, entered chan<- string) <-chan error {
	ch := make(chan error, 1)
	go func() {
		raw, err := l.Accept()
		if err == nil {
			err = serveSQLServerTestConn(raw, cert, stall, entered)
		}
		ch <- err
	}()
	return ch
}

func TestSQLServerHandshakeAndPingTimeout(t *testing.T) {
	cert, path := sqlServerTestCertificates(t, false)
	for _, stage := range []string{"prelogin", "TLS", "login", "Ping"} {
		t.Run(stage, func(t *testing.T) {
			l, cfg := startSQLServerTestListener(t)
			cfg.DBCAFile = path
			entered := make(chan string, 1)
			done := acceptSQLServerTestConn(l, cert, stage, entered)
			start := time.Now()
			pool, err := openSQLServer(cfg, 350*time.Millisecond)
			if pool != nil || err == nil || !strings.Contains(err.Error(), "時間切れ") || time.Since(start) > 2*time.Second {
				t.Fatalf("期限検査 err=%v 時間=%v", err, time.Since(start))
			}
			select {
			case <-entered:
			default:
				t.Fatal("指定した段階に到達しませんでした")
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("相手側でEOFを確認できません %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ソケットが残っています")
			}
		})
	}
}
func TestSQLServerRejectsUnverifiedTLS(t *testing.T) {
	for _, tc := range []string{"未知のCA", "名前不一致", "期限切れ"} {
		t.Run(tc, func(t *testing.T) {
			cert, path := sqlServerTestCertificates(t, tc == "期限切れ")
			l, cfg := startSQLServerTestListener(t)
			if tc != "未知のCA" {
				cfg.DBCAFile = path
			}
			if tc == "名前不一致" {
				cfg.DBHost = "localhost"
			}
			done := acceptSQLServerTestConn(l, cert, "", nil)
			pool, err := openSQLServer(cfg, 2*time.Second)
			if pool != nil || err == nil || err.Error() != "SQL ServerとのTLS接続に失敗しました" {
				t.Fatalf("TLS拒否 err=%v", err)
			}
			if serverErr := <-done; serverErr == nil {
				t.Fatal("証明書拒否を確認できませんでした")
			}
		})
	}
}
func TestSQLServerPoolConnectionLifetime(t *testing.T) {
	cert, path := sqlServerTestCertificates(t, false)
	l, cfg := startSQLServerTestListener(t)
	cfg.DBCAFile = path
	cfg.MaxOpenConnections = 3
	cfg.MaxIdleConnections = 2
	first := acceptSQLServerTestConn(l, cert, "", nil)
	pool, err := openSQLServer(cfg, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	a, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.PingContext(ctx); err != nil {
		t.Fatal("起動確認で解放した接続を再利用できません")
	}
	entered := make(chan string, 1)
	stalled := acceptSQLServerTestConn(l, cert, "Ping", entered)
	short, end := context.WithTimeout(ctx, 350*time.Millisecond)
	defer end()
	failed := make(chan error, 1)
	go func() {
		c, err := pool.Conn(short)
		if c != nil {
			c.Close()
		}
		failed <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("新規接続がPingに到達しません")
	}
	second := acceptSQLServerTestConn(l, cert, "", nil)
	b, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := <-failed; err == nil || !strings.Contains(err.Error(), "時間切れ") {
		t.Fatalf("呼出元の期限 err=%v", err)
	}
	if err := <-stalled; err != nil {
		t.Fatal(err)
	}
	if err := a.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if s := pool.Stats(); s.OpenConnections != 2 || s.InUse != 2 || s.MaxOpenConnections != 3 {
		t.Fatalf("プール統計=%+v", s)
	}
	a.Close()
	b.Close()
	pool.Close()
	for _, done := range []<-chan error{first, second} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("プール終了後に接続が残っています")
		}
	}
}

func TestSQLServerConnectionErrorPrivacy(t *testing.T) {
	const marker = "fixture-sensitive-detail"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{mssql.Error{Number: 18456, Message: marker}, "認証"},
		{fmt.Errorf("TLS Handshake failed: %s", marker), "TLS"},
		{&net.OpError{Op: "dial", Err: errors.New(marker)}, "ネットワーク"},
		{fmt.Errorf("%s: %w", marker, context.DeadlineExceeded), "時間切れ"},
		{errors.New(marker), "接続またはPing"},
	} {
		safe := safeSQLServerError(tc.err)
		if strings.Contains(safe.Error(), marker) || !strings.Contains(safe.Error(), tc.want) {
			t.Fatal("接続エラーの分類が不正です")
		}
		for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
			buf := captureServiceLogs(t, level)
			logServiceError(slog.LevelError, "database_connect_failed", safe)
			if strings.Contains(buf.String(), marker) || !strings.Contains(buf.String(), tc.want) {
				t.Fatal("接続ログの秘匿または分類に失敗")
			}
		}
	}
}

func TestSQLServerFailureStopsStartup(t *testing.T) {
	for _, mode := range []string{"HTTP", "MCP"} {
		for _, level := range []string{"info", "debug"} {
			t.Run(mode+"/"+level, func(t *testing.T) {
				dir := t.TempDir()
				configFile, apiFile := filepath.Join(dir, "config.json"), filepath.Join(dir, "api.json")
				writeTestFile(t, apiFile, `{}`)
				cfg := sqlServerTestConfig()
				cfg.DBPasswordEnv = "NYAN_TEST_SQLSERVER_STARTUP_EMPTY"
				cfg.Log.Level = level
				t.Setenv(cfg.DBPasswordEnv, "")
				content, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, configFile, string(content))
				args := []string{"-test.run=^TestTLSStartupCommandHelper$", "--", "--config", configFile, "--api", apiFile}
				if mode == "MCP" {
					args = append(args, "--mcp-server", "fixture")
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], args...)
				cmd.Env = append(os.Environ(), "NYAN_TLS_STARTUP_HELPER=1")
				output, err := cmd.CombinedOutput()
				if err == nil || ctx.Err() != nil || !bytes.Contains(output, []byte("database_connect_failed")) || !bytes.Contains(output, []byte("DBPasswordEnv")) {
					t.Fatal("受付前の接続設定エラーを確認できません")
				}
				for _, s := range []string{cfg.DBPassword, cfg.DBUsername, cfg.DBName, cfg.DBPasswordEnv, "sqlserver://", "http_server_starting", "mcp_stdio_starting", "api_config_loaded"} {
					if bytes.Contains(output, []byte(s)) {
						t.Fatal("秘密情報または受付開始を出力しました")
					}
				}
			})
		}
	}
}

// tools/sqlserver-connection/run.sh からだけ明示的に実行する、専用DBの読取り試験。
func loadSQLServerTestConfig(t *testing.T, path string) Config {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("一時設定を読めません")
	}
	var cfg Config
	if json.Unmarshal(raw, &cfg) != nil || cfg.DatabaseType != "sqlserver" || cfg.DBHost != "127.0.0.1" || cfg.DBPort != "11433" || cfg.DBName != "nyanql_sqlserver_test" || cfg.DBUsername != "nyanql_probe_login" || cfg.DBPassword != "" || cfg.DBPasswordEnv != "NYANQL_SQLSERVER_LIVE_PASSWORD" || cfg.DBTrustServerCertificate || cfg.DBCAFile == "" || cfg.MaxOpenConnections != 2 || cfg.MaxIdleConnections != 2 {
		t.Fatal("専用DBの試験条件と異なります")
	}
	if err := adjustPaths(filepath.Dir(path), &cfg); err != nil {
		t.Fatal("試験CAのパス解決に失敗")
	}
	return cfg
}

func TestSQLServerLiveConnection(t *testing.T) {
	path := os.Getenv("NYANQL_SQLSERVER_LIVE_CONFIG")
	if path == "" {
		t.Skip("専用SQL Serverでの読取り試験は端末から明示的に実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	old := dbType
	t.Cleanup(func() { dbType = old })
	pool, err := connectDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if stats := pool.Stats(); stats.OpenConnections != 1 || stats.Idle != 1 || dbType != "sqlserver" {
		t.Fatal("起動Ping後にアイドル接続がありません")
	}
	t.Log("本体connectDBの起動Ping成功")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	connect := func() *sql.Conn {
		c, err := pool.Conn(ctx)
		if err != nil {
			t.Fatal("プール接続の取得に失敗")
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	session := func(c *sql.Conn) int {
		var n int
		if err := c.QueryRowContext(ctx, `SELECT @@SPID WHERE DB_NAME()=@p1 AND ORIGINAL_LOGIN()=@p2`, cfg.DBName, cfg.DBUsername).Scan(&n); err != nil || n <= 0 {
			t.Fatal("専用DB・専用ログイン・セッションの照合に失敗")
		}
		return n
	}
	first := connect()
	id := session(first)
	var one int
	if err := first.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatal("SELECT 1の照合に失敗")
	}
	const sample = "日本語 O'Reilly"
	q, args, err := prepareQueryWithParams("SELECT CAST(/*value*/'sample' AS nvarchar(64))", map[string]any{"value": sample})
	if err != nil || len(args) != 1 {
		t.Fatal("バインド変換に失敗")
	}
	var value string
	if err := first.QueryRowContext(ctx, q, args...).Scan(&value); err != nil || value != sample {
		t.Fatal("文字列の別引数による完全一致に失敗")
	}
	if err := first.Close(); err != nil {
		t.Fatal("接続をプールに戻せません")
	}
	reused := connect()
	if session(reused) != id {
		t.Fatal("同一物理接続が再利用されませんでした")
	}
	other := connect()
	second := session(other)
	if second == id || pool.Stats().InUse != 2 {
		t.Fatal("別の物理接続を確認できません")
	}
	if err := reused.PingContext(ctx); err != nil {
		t.Fatal("2接続確立後の再利用接続でPing失敗")
	}
	t.Logf("SELECT 1・文字列完全一致・同一セッション再利用・別セッション確立に成功（セッション %d / %d）", id, second)
}

func TestR05ClassificationAndSchema(t *testing.T) {
	old := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = old })
	for _, tc := range []struct {
		sql   string
		rows  bool
		names []string
	}{
		{";;; -- start\n ;WITH c(n) AS (SELECT 1), d AS (SELECT n FROM c) SELECT n FROM d UNION ALL SELECT n FROM c;;", true, []string{"n"}},
		{"SELECT 'OUTPUT; SELECT' AS [x]]y], (SELECT 1) AS n", true, []string{"x]y", "n"}},
		{"UPDATE t SET x=1. OUTPUT inserted.x", true, []string{"x"}},
		{"UPDATE t SET x=time OUTPUT inserted.x", true, []string{"x"}},
		{"UPDATE t SET x=2 OUTPUT CURRENT_TIMESTAMP", true, nil},
		{"INSERT t(n) SELECT n FROM (SELECT n FROM x UNION ALL SELECT n FROM y) AS z", false, nil},
		{"INSERT dbo.output([output]) VALUES (@output)", false, nil},
		{"UPDATE dbo.output SET output = 1, [a]]OUTPUT] = @output WHERE output = 2", false, nil},
		{"DELETE FROM dbo.output WHERE name='it''s OUTPUT' AND id IN (SELECT id FROM dbo.output)", false, nil},
		{"WITH c AS (SELECT id FROM t) UPDATE c SET id = CASE WHEN id=0 THEN output ELSE -1 END", false, nil},
		{"UPDATE t SET output = 1 /* a /* OUTPUT */ OUTPUT */ OuTPuT\n INSERTED.output AS [a]]b], deleted.id FROM t WHERE id=1", true, []string{"a]b", "id"}},
		{"INSERT INTO dbo.output (n) OUTPUT inserted.n, (1+2) AS v SELECT n FROM t UNION SELECT n FROM u", true, []string{"n", "v"}},
		{"DELETE t OUTPUT DELETED.id AS \"the\"\"id\" FROM t WHERE EXISTS(SELECT 1)", true, []string{"the\"id"}},
		{"WITH c AS (SELECT id FROM t) DELETE FROM c OUTPUT deleted.id INTO dbo.output(id) WHERE id=3", false, nil},
		{"UPDATE t SET n=1 OUTPUT deleted.n INTO #copy (old) OUTPUT INSERTED.n AS new FROM t WHERE t.id=1", true, []string{"new"}},
		{"INSERT t OUTPUT inserted.id INTO @output OUTPUT inserted.name VALUES ('OUTPUT INTO')", true, []string{"name"}},
		{"INSERT INTO t SELECT output FROM dbo.output UNION ALL SELECT @output", false, nil},
		{";WITH c AS (SELECT 1 AS n) INSERT INTO t OUTPUT inserted.n SELECT n FROM c", true, []string{"n"}},
		{"DELETE TOP (2) FROM [output] OUTPUT deleted.* WHERE id=0", true, nil},
		{"UPDATE t SET x=4 OUTPUT inserted.id, deleted.id", true, nil},
		{"INSERT t OUTPUT inserted.id + 1 VALUES (1)", true, nil},
		{"UPDATE t SET x=1 OUTPUT inserted.x /* outer /*, junk*/ SELECT AS nope */ AS v", true, []string{"v"}},
	} {
		q, args, rows, err := prepareSQLExecution(tc.sql, nil)
		if err != nil || rows != tc.rows || q != tc.sql || len(args) != 0 {
			t.Errorf("%s 判定=%v err=%v", tc.sql, rows, err)
			continue
		}
		want := sqlMutationOutputSchema()
		if rows {
			want = sqlResultSetOutputSchema(tc.names, tc.names != nil)
		}
		if got := generateSQLOutputSchemaFromSource(tc.sql); !reflect.DeepEqual(got, want) {
			t.Errorf("%s スキーマ=%v 期待=%v", tc.sql, got, want)
		}
	}
	for _, src := range []string{"SELECT 1; SELECT 2", ";UPDATE t SET x=1; DELETE t;", "SELECT 1 SELECT 2", "INSERT t VALUES(1) SELECT 2", "INSERT t SELECT 1 SELECT 2", "UPDATE t SET x=1 DELETE t", "DELETE t SELECT 1", "INSERT t DEFAULT VALUES EXEC p", "WITH c AS (SELECT 1 n) SELECT n FROM c WITH d AS (SELECT 1 n) SELECT n FROM d", "SELECT n INTO #other FROM t", "SELECT @v = id FROM t", "SELECT 1 DBCC CHECKIDENT(t)", "EXEC p", "MERGE dbo.t USING s ON 1=1 WHEN MATCHED THEN DELETE OUTPUT deleted.id;", "DECLARE @v int", "SELECT (1", "SELECT 'unclosed"} {
		if _, _, _, err := prepareSQLExecution(src, nil); err == nil {
			t.Errorf("未対応の文を受理 %s", src)
		}
	}
	src := "UPDATE t SET n=/*n*/1 /*IF flag != null*/ OUTPUT inserted.n /*END*/"
	if got := generateSQLOutputSchemaFromSource(src); !reflect.DeepEqual(got, sqlResponseOutputSchema(map[string]any{})) {
		t.Fatal("条件付きOUTPUTが固定スキーマになりました", got)
	}
	for _, active := range []bool{false, true} {
		params := map[string]any{"n": 7}
		if active {
			params["flag"] = true
		}
		q, args, rows, err := prepareSQLExecution(processConditionals(src, params), params)
		if err != nil || rows != active || !reflect.DeepEqual(args, []any{7}) || !strings.Contains(q, "@p1") {
			t.Fatalf("条件 %t SQL=%s 引数=%v err=%v", active, q, args, err)
		}
	}
	for _, kind := range []string{"sqlite3", "duckdb", "mysql", "postgres"} {
		dbType = kind
		for _, tc := range []struct {
			sql  string
			rows bool
		}{{"SELECT n FROM t", true}, {"WITH c AS (SELECT n FROM t) SELECT n FROM c", true}, {"UPDATE t SET n=1 RETURNING n", true}, {"UPDATE t SET n=1", false}, {"DELETE FROM t OUTPUT deleted.n", false}} {
			q, _, rows, err := prepareSQLExecution(tc.sql, nil)
			want := sqlMutationOutputSchema()
			if tc.rows {
				want = sqlResultSetOutputSchema([]string{"n"}, true)
			}
			if err != nil || rows != tc.rows || q != tc.sql || !reflect.DeepEqual(generateSQLOutputSchemaFromSource(q), want) {
				t.Fatalf("%s の互換性 %s", kind, tc.sql)
			}
		}
	}
}

// QueryとExec、RowsAffectedの実呼出しを記録する。先行書込みだけはSQLiteへ渡し、別接続からROLLBACKを照合する。
type r05Connector struct {
	observe          func(context.Context, string, string) error
	path, failure    string
	faultAt          string
	connections      int
	count            int
	calls            []string
	affected, closed int
}

func (c *r05Connector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }
func (c *r05Connector) Connect(context.Context) (driver.Conn, error) {
	db, err := c.Driver().Open(c.path)
	if err != nil {
		return nil, err
	}
	c.connections++
	return &r05Conn{db.(*sqlite3.SQLiteConn), c}, nil
}

type r05Conn struct {
	*sqlite3.SQLiteConn
	recorder *r05Connector
}
type r05Result struct{ r *r05Connector }

// R03では指定した操作だけで、架空の非公開文言を持つドライバエラーを返す。
func (c *r05Connector) fault(op string) error {
	if c.faultAt == "bad-conn-"+op {
		c.faultAt = ""
		return fmt.Errorf("R03-fixture-connection: %w", driver.ErrBadConn)
	}
	if c.faultAt != op {
		return nil
	}
	return fmt.Errorf("R03-fixture-wrapper: %w", mssql.Error{Number: 2627, Message: "R03-fixture-primary", All: []mssql.Error{
		{Number: 2601, Message: "R03-fixture-first"}, {Number: 2627, Message: "R03-fixture-primary"},
	}})
}

func (c *r05Connector) observeSQL(ctx context.Context, stage, sqlText string) error {
	if c.observe != nil {
		return c.observe(ctx, stage, sqlText)
	}
	return nil
}
func (c *r05Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.recorder.observeSQL(ctx, "Begin", ""); err != nil {
		return nil, err
	}
	if err := c.recorder.fault("begin"); err != nil {
		return nil, err
	}
	tx, err := c.SQLiteConn.BeginTx(ctx, opts)
	if err != nil || c.recorder.faultAt != "commit" {
		return tx, err
	}
	return r03CommitFailure{tx, c.recorder}, nil
}

type r03CommitFailure struct {
	driver.Tx
	recorder *r05Connector
}

func (tx r03CommitFailure) Commit() error {
	if err := tx.Rollback(); err != nil {
		return err
	}
	return tx.recorder.fault("commit")
}

func (v r05Result) LastInsertId() (int64, error) { panic("LastInsertIdは使用できません") }
func (v r05Result) RowsAffected() (int64, error) {
	v.r.affected++
	return int64(v.r.count), v.r.fault("affected")
}
func (c *r05Conn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.recorder.calls = append(c.recorder.calls, "Exec")
	if err := c.recorder.observeSQL(ctx, "Exec", q); err != nil {
		return nil, err
	}
	if strings.HasPrefix(q, "INSERT INTO saved ") {
		return c.SQLiteConn.ExecContext(ctx, q, args)
	}
	if err := c.recorder.fault("exec"); err != nil {
		return nil, err
	}
	if c.recorder.failure == "constraint" {
		return nil, errors.New("試験用の制約違反")
	}
	return r05Result{c.recorder}, nil
}
func (c *r05Conn) QueryContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	c.recorder.calls = append(c.recorder.calls, "Query")
	if err := c.recorder.observeSQL(ctx, "Query", q); err != nil {
		return nil, err
	}
	if err := c.recorder.fault("query"); err != nil {
		return nil, err
	}
	return &r05Rows{r: c.recorder, ctx: ctx, query: q}, nil
}

type r05Rows struct {
	ctx   context.Context
	query string
	r     *r05Connector
	sent  int
}

func (r *r05Rows) Columns() []string {
	if r.r.failure == "metadata" {
		return nil
	}
	return []string{"id", "名前"}
}
func (r *r05Rows) ColumnTypeDatabaseTypeName(i int) string {
	if i == 0 {
		return "INT"
	}
	return "NVARCHAR"
}
func (r *r05Rows) Close() error {
	r.r.closed++
	if err := r.r.fault("close"); err != nil {
		return err
	}
	if r.r.failure == "close" {
		return errors.New("試験用Closeエラー")
	}
	return nil
}
func (r *r05Rows) Next(dest []driver.Value) error {
	if r.sent >= r.r.count {
		if err := r.r.observeSQL(r.ctx, "Next", r.query); err != nil {
			return err
		}
		if err := r.r.fault("next"); err != nil {
			return err
		}
		if r.r.failure == "late" {
			return errors.New("試験用の取得後エラー")
		}
		return io.EOF
	}
	r.sent++
	dest[0], dest[1] = int64(r.sent), fmt.Sprintf("値%d", r.sent)
	if r.r.failure == "conversion" && r.sent == r.r.count {
		dest[0] = "非公開の試験値"
	}
	return nil
}
func (r *r05Rows) HasNextResultSet() bool { return r.r.failure == "extra" || r.r.failure == "advance" }
func (r *r05Rows) NextResultSet() error {
	if r.r.failure == "advance" {
		return errors.New("試験用の次結果エラー")
	}
	return nil
}

func setupR05DB(t *testing.T) (*r05Connector, *sql.DB) {
	t.Helper()
	resetJavascriptInclude(t)
	c := &r05Connector{path: filepath.Join(t.TempDir(), "rows.db")}
	reader, err := sql.Open("sqlite3", c.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = reader.Exec("CREATE TABLE saved (n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	previous, kind := db, dbType
	pool := sql.OpenDB(c)
	pool.SetMaxOpenConns(1)
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { db, dbType = previous, kind; pool.Close(); reader.Close() })
	return c, reader
}

// 外側の応答を検査したうえで、経路固有のSQL結果部分を返す。
func r05Route(t *testing.T, route string, files []string) (any, error) {
	t.Helper()
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"op": {SQL: files}}, filepath.Join(filepath.Dir(files[0]), "api.json"), [32]byte{})
	envelope := func(v any) (any, error) {
		m, ok := v.(map[string]any)
		if !ok || m["success"] != true || m["status"] != float64(200) {
			return nil, fmt.Errorf("SQL応答が失敗 %v", v)
		}
		if len(m) != 3 {
			t.Fatalf("SQL応答の外形 %v", v)
		}
		return m["result"], nil
	}
	switch route {
	case "HTTP", "JSON-RPC":
		path, body := "/op", "{}"
		if route == "JSON-RPC" {
			path, body = "/nyan-rpc", `{"jsonrpc":"2.0","method":"op","id":7,"params":{}}`
		}
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		if route == "HTTP" {
			handleRequestWithSnapshot(snapshot, rec, req)
		} else {
			handleJSONRPCWithSnapshot(snapshot, rec, req)
		}
		v := decodeTestJSONObject(t, rec.Body.Bytes())
		if rec.Code != 200 || v["error"] != nil {
			return nil, fmt.Errorf("SQL要求のエラー %v", v)
		}
		if route == "HTTP" {
			return envelope(v)
		}
		if v["jsonrpc"] != "2.0" || v["id"] != float64(7) {
			t.Fatalf("RPC応答の外形 %v", v)
		}
		inner, ok := v["result"].(map[string]any)
		if !ok || len(inner) != 2 || inner["success"] != true {
			t.Fatalf("JSON-RPCのSQL応答 %v", v)
		}
		return inner["result"], nil
	case "内部API":
		body, err := executeSQLAPIInExecution(context.Background(), "op", files, nil, nil)
		if err != nil {
			return nil, err
		}
		return envelope(decodeTestJSONObject(t, body))
	case "nyanRunSQL", "nyanCallMe":
		code := "nyanCallMe({api:'op'})"
		if route == "nyanRunSQL" {
			var calls []string
			for _, f := range files {
				calls = append(calls, fmt.Sprintf("nyanRunSQL(%q)", f))
			}
			code = strings.Join(calls, ";")
		}
		body, err := runScriptWithSnapshot(snapshot, []string{writeTestScript(t, code)}, map[string]any{})
		if err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal([]byte(body), &value); err != nil {
			t.Fatal(err)
		}
		if route == "nyanCallMe" {
			return envelope(value)
		}
		return value, nil
	default:
		server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "op"}}}
		msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"op","arguments":{}}}`
		var v map[string]any
		if route == "MCP-HTTP" {
			rec := performTestMCPRequest(t, snapshot, server, msg, "")
			v = decodeTestJSONObject(t, rec.Body.Bytes())
		} else {
			server.Transport = "stdio"
			state := mcpStdioReady
			v, _ = handleMCPStdioMessage(snapshot, "mcp", server, &state, []byte(msg))
		}
		if v["jsonrpc"] != "2.0" || fmt.Sprint(v["id"]) != "1" {
			t.Fatalf("MCP応答の外形 %v", v)
		}
		raw, _ := json.Marshal(v["result"])
		m := decodeTestJSONObject(t, raw)
		if m["isError"] == true {
			return nil, fmt.Errorf("MCPツールの失敗 %v", m["content"])
		}
		content := m["content"].([]any)[0].(map[string]any)
		if content["type"] != "text" || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(content["text"].(string))), m["structuredContent"]) {
			t.Fatal("MCP応答の内容が一致しません")
		}
		return envelope(m["structuredContent"])
	}
}

func TestR05Routes(t *testing.T) {
	c, reader := setupR05DB(t)
	dir := t.TempDir()
	file, prior := filepath.Join(dir, "op.sql"), filepath.Join(dir, "prior.sql")
	writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
	for _, route := range []string{"HTTP", "JSON-RPC", "内部API", "nyanRunSQL", "nyanCallMe", "MCP-HTTP", "MCP-stdio"} {
		for _, tc := range []struct {
			name, q, method, failure string
			n                        int
		}{
			{"通常INSERT", "INSERT t VALUES(1), (2)", "Exec", "", 2}, {"通常UPDATE", "UPDATE t SET n=1 WHERE id=0", "Exec", "", 0}, {"通常DELETE", "DELETE t WHERE id=1", "Exec", "", 1},
			{"直接INSERT", "INSERT t OUTPUT inserted.id, inserted.n AS [名前] VALUES(1)", "Query", "", 1}, {"直接UPDATE", "UPDATE t SET n=2 OUTPUT inserted.id, inserted.n AS [名前]", "Query", "", 2},
			{"直接DELETE0行", "DELETE t OUTPUT deleted.id, deleted.n AS [名前] WHERE id=0", "Query", "", 0},
			{"INTO", "DELETE t OUTPUT deleted.id INTO #s WHERE id=1", "Exec", "", 1}, {"両OUTPUT", "UPDATE t SET n=1 OUTPUT deleted.id INTO #s OUTPUT inserted.id, inserted.n AS [名前]", "Query", "", 2},
			{"制約違反", "INSERT t VALUES (1)", "Exec", "constraint", 0}, {"読取後失敗", "DELETE t OUTPUT deleted.id", "Query", "late", 1}, {"型変換失敗", "DELETE t OUTPUT deleted.id", "Query", "conversion", 2}, {"列メタデータなし", "DELETE t OUTPUT deleted.id", "Query", "metadata", 0}, {"Close失敗", "DELETE t OUTPUT deleted.id", "Query", "close", 1}, {"次セット", "DELETE t OUTPUT deleted.id", "Query", "extra", 1}, {"次セット失敗", "DELETE t OUTPUT deleted.id", "Query", "advance", 1}, {"複数文", "INSERT t VALUES(2) SELECT 3", "", "batch", 0},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				writeTestFile(t, file, tc.q)
				files := []string{file}
				var methods []string
				if tc.failure != "" {
					files = []string{prior, file}
					methods = append(methods, "Exec")
				}
				if tc.method != "" {
					methods = append(methods, tc.method)
				}
				c.count, c.failure, c.calls, c.affected, c.closed = tc.n, tc.failure, nil, 0, 0
				got, err := r05Route(t, route, files)
				if !reflect.DeepEqual(c.calls, methods) {
					t.Fatalf("ドライバ呼出し=%v 期待=%v", c.calls, methods)
				}
				if tc.method == "Query" && c.closed != 1 {
					t.Fatalf("Close=%d", c.closed)
				}
				if tc.failure != "" {
					var n int
					if err == nil || reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 0 {
						t.Fatalf("失敗時 err=%v 残存=%d", err, n)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if tc.method == "Exec" {
					want := map[string]any{}
					if route == "nyanRunSQL" {
						want["rowsAffected"] = float64(tc.n)
					}
					if c.affected != 1 || !reflect.DeepEqual(got, want) {
						t.Fatalf("更新件数の取得=%d 結果=%v", c.affected, got)
					}
				} else {
					if tc.n == 0 && route == "nyanRunSQL" {
						if got != nil {
							t.Fatal(got)
						}
						return
					}
					rows, ok := got.([]any)
					if !ok || len(rows) != tc.n {
						t.Fatalf("行結果=%v", got)
					}
					seen := map[int]bool{}
					for _, v := range rows {
						m := v.(map[string]any)
						id := int(m["id"].(float64))
						if id < 1 || id > tc.n || seen[id] || len(m) != 2 || m["名前"] != fmt.Sprintf("値%d", id) {
							t.Fatal(rows)
						}
						seen[id] = true
					}
					if err := validateJSONSchemaValue(generateSQLOutputSchemaFromSource(tc.q), map[string]any{"success": true, "status": 200, "result": rows}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestR05CaughtReadFailureRollsBack(t *testing.T) {
	c, reader := setupR05DB(t)
	dir := t.TempDir()
	prior, bad := filepath.Join(dir, "prior.sql"), filepath.Join(dir, "bad.sql")
	writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
	writeTestFile(t, bad, "DELETE t OUTPUT deleted.id")
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"op": {SQL: []string{bad}}}, filepath.Join(dir, "api.json"), [32]byte{})
	for _, failure := range []string{"late", "close", "extra", "advance", "conversion"} {
		for _, call := range []string{fmt.Sprintf("nyanRunSQL(%q)", bad), "nyanCallMe({api:'op'})"} {
			c.calls, c.failure, c.count = nil, failure, 1
			params := map[string]any{}
			js := fmt.Sprintf("nyanRunSQL(%q); try {%s} catch(e) {nyanAllParams.caught=true}; ({success:true,status:200})", prior, call)
			_, err := runScriptWithSnapshot(snapshot, []string{writeTestScript(t, js)}, params)
			var n int
			if err == nil || params["caught"] != true || !reflect.DeepEqual(c.calls, []string{"Exec", "Query"}) || reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 0 {
				t.Fatalf("捕捉した読取失敗 %s err=%v 残存=%d", failure, err, n)
			}
		}
	}
}

// 一時表の作成・操作・破棄を同じ物理接続に固定する。通常の全体試験では実行しない。
func TestR05LiveOutput(t *testing.T) {
	path := os.Getenv("NYANQL_SQLSERVER_OUTPUT_CONFIG")
	if path == "" {
		t.Skip("専用SQL Serverの一時表試験は端末から明示的に実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	kind := dbType
	defer func() { dbType = kind }()
	pool, err := connectDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal("接続取得失敗")
	}
	defer conn.Close()
	var spid int
	if err := conn.QueryRowContext(ctx, "SELECT @@SPID WHERE DB_NAME()=@p1 AND ORIGINAL_LOGIN()=@p2", cfg.DBName, cfg.DBUsername).Scan(&spid); err != nil {
		t.Fatal("専用DB・ログイン照合失敗")
	}
	number := func(err error) int32 {
		var e mssql.Error
		if errors.As(err, &e) {
			return e.Number
		}
		return 0
	}
	for _, table := range []struct{ name, columns string }{{"#nyanql_r05_item", "id INT IDENTITY PRIMARY KEY,n NVARCHAR(32) NOT NULL UNIQUE"}, {"#nyanql_r05_audit", "id INT NOT NULL,n NVARCHAR(32) NOT NULL"}} {
		// CREATEの送信後に応答を失った場合にも後片付けを試みる。
		defer func(name string) {
			c, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if _, err := conn.ExecContext(c, "DROP TABLE IF EXISTS "+name); err != nil {
				t.Errorf("一時表の後片付けに失敗 (番号%d)", number(err))
			}
		}(table.name)
		if _, err := conn.ExecContext(ctx, "CREATE TABLE "+table.name+" ("+table.columns+")"); err != nil {
			t.Fatalf("引数なしのローカル一時表作成に失敗 (番号%d)", number(err))
		}
	}
	t.Logf("専用ログインでローカル一時表2個を引数なしで作成、セッション%d", spid)
	prepare := func(src string, params map[string]any, wantRows bool) (string, []any) {
		t.Helper()
		q, args, rows, err := prepareSQLExecution(processConditionals(processWhereBlock(src, params), params), params)
		if err != nil || rows != wantRows {
			t.Fatal("本体のバインド・実行方法の照合に失敗")
		}
		return q, args
	}
	mutate := func(src string, params map[string]any, want int64) error {
		t.Helper()
		q, args := prepare(src, params, false)
		r, err := conn.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err != nil || n != want {
			t.Fatalf("更新件数=%d 期待=%d エラー=%t", n, want, err != nil)
		}
		return nil
	}
	exec := func(src string, p map[string]any, want int64) {
		t.Helper()
		if err := mutate(src, p, want); err != nil {
			t.Fatalf("更新失敗 (番号%d)", number(err))
		}
	}
	// NyanQLの結果読取り・JSON生成とスキーマを通し、順序に依存せず名前とIDを照合する。
	query := func(src string, p map[string]any) map[string]int {
		t.Helper()
		q, args := prepare(src, p, true)
		r, err := conn.QueryContext(ctx, q, args...)
		if err != nil {
			t.Fatalf("Query失敗 (番号%d)", number(err))
		}
		data, err := RowsToJSON(r)
		closeErr := r.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("結果読取り失敗 (番号%d)", number(errors.Join(err, closeErr)))
		}
		var rows []any
		if err := json.Unmarshal(data, &rows); err != nil {
			t.Fatal("JSON行の復元に失敗")
		}
		if rows == nil {
			rows = []any{}
		}
		if err := validateJSONSchemaValue(generateSQLOutputSchemaFromSource(src), map[string]any{"success": true, "status": 200, "result": rows}); err != nil {
			t.Fatal("行と出力スキーマが不一致")
		}
		found := map[string]int{}
		for _, v := range rows {
			row, ok := v.(map[string]any)
			if !ok {
				t.Fatal("結果行がオブジェクトではありません")
			}
			id, ok := row["id"].(float64)
			name, nok := row["名前"].(string)
			if len(row) != 2 || !ok || !nok || id <= 0 || id != float64(int(id)) || found[name] != 0 {
				t.Fatal("列名・型・値が不一致")
			}
			found[name] = int(id)
		}
		return found
	}
	equal := func(got, want map[string]int) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatal("行集合が期待値と不一致")
		}
	}
	const item = "SELECT id,n AS [名前] FROM #nyanql_r05_item"
	const audit = "SELECT id,n AS [名前] FROM #nyanql_r05_audit"
	const insert = "INSERT INTO #nyanql_r05_item(n) VALUES(/*n*/'手本')"
	exec("INSERT INTO #nyanql_r05_item(n) VALUES(/*a*/'a'),(/*b*/'b')", map[string]any{"a": "甲", "b": "乙"}, 2)
	equal(query(item, nil), map[string]int{"甲": 1, "乙": 2})
	exec("UPDATE #nyanql_r05_item SET n=/*n*/'x' WHERE id=1", map[string]any{"n": "改"}, 1)
	equal(query(item, nil), map[string]int{"改": 1, "乙": 2})
	exec("UPDATE #nyanql_r05_item SET n=N'対象外' WHERE id=0", nil, 0)
	err = mutate(insert, map[string]any{"n": "改"}, 0)
	if n := number(err); n != 2627 && n != 2601 {
		t.Fatalf("一意制約違反を確認できません (番号%d)", n)
	}
	equal(query(item, nil), map[string]int{"改": 1, "乙": 2})
	t.Logf("通常INSERT=2、UPDATE=1、0件更新=0、重複は番号%d、失敗後の内容は不変", number(err))
	exec("DELETE FROM #nyanql_r05_item WHERE id=2", nil, 1)
	equal(query(item, nil), map[string]int{"改": 1})
	t.Log("通常DELETE=1、削除後の内容を照合")
	added := query("INSERT INTO #nyanql_r05_item(n) OUTPUT inserted.id, inserted.n AS [名前] VALUES (/*a*/'a'),(/*b*/'b')", map[string]any{"a": "三'号", "b": "四号"})
	a, b := added["三'号"], added["四号"]
	if len(added) != 2 || a <= 2 || b <= 2 || a == b {
		t.Fatal("採番値の照合に失敗")
	}
	equal(query(item, nil), map[string]int{"改": 1, "三'号": a, "四号": b})
	equal(query(";WITH c AS (SELECT id,n FROM #nyanql_r05_item WHERE id=/*id*/0) UPDATE c SET n=N'更新' OUTPUT inserted.id, inserted.n AS [名前]", map[string]any{"id": a}), map[string]int{"更新": a})
	equal(query("DELETE FROM #nyanql_r05_item OUTPUT deleted.id, deleted.n AS [名前] WHERE id=0", nil), map[string]int{})
	equal(query("DELETE FROM #nyanql_r05_item OUTPUT deleted.id, deleted.n AS [名前] WHERE id=/*id*/0", map[string]any{"id": b}), map[string]int{"四号": b})
	t.Logf("直接OUTPUTでINSERTの2採番値（%d、%d）・CTE UPDATEの1行・DELETEの0行と1行を照合", a, b)
	const captureOnly = "UPDATE #nyanql_r05_item SET n=N'保存' OUTPUT deleted.id, deleted.n INTO #nyanql_r05_audit(id,n) WHERE id=1"
	// 製品のExecとは別に、同じSQLをロールバックする診断用Queryでも実行し、列・行・次結果がないことを実測する。
	func() {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal("診断用トランザクションを開始できません")
		}
		defer tx.Rollback()
		r, err := tx.QueryContext(ctx, captureOnly)
		if err != nil {
			t.Fatalf("INTOの診断に失敗 (番号%d)", number(err))
		}
		defer r.Close()
		cols, err := r.Columns()
		if err != nil || len(cols) != 0 || r.Next() || r.NextResultSet() || r.Err() != nil || r.Close() != nil {
			t.Fatal("INTOだけのSQLが結果を返したか読取りに失敗")
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal("診断用トランザクションの取消しに失敗")
		}
	}()
	equal(query(audit, nil), map[string]int{})
	t.Log("OUTPUT INTOだけの診断用Queryは列0・行0・追加結果なし、ROLLBACK後の保存先は空")
	exec(captureOnly, nil, 1)
	equal(query(audit, nil), map[string]int{"改": 1})
	equal(query("UPDATE #nyanql_r05_item SET n=N'完了' OUTPUT deleted.id, deleted.n INTO #nyanql_r05_audit(id,n) OUTPUT inserted.id, inserted.n AS [名前] WHERE id=/*id*/0", map[string]any{"id": a}), map[string]int{"完了": a})
	equal(query(audit, nil), map[string]int{"改": 1, "更新": a})
	equal(query(item, nil), map[string]int{"保存": 1, "完了": a})
	t.Log("OUTPUT INTOのみはExecで1件、両OUTPUTはQueryで直接1行、いずれも保存先と変更元の内容を照合")
}

func TestR05ReviewIdentifiers(t *testing.T) {
	old := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = old })
	for _, tc := range []struct {
		name, source string
		columns      []string
	}{
		{"A", "SELECT offset\nFROM (VALUES (1)) AS t(offset);", []string{"offset"}},
		{"B", "SELECT 1 AS throw;", []string{"throw"}},
		{"C", "SELECT t.n offset, t.id\nFROM (VALUES (7, 1)) AS t(n, id);", nil},
		{"D", "INSERT INTO #r05_review_items ([offset])\nOUTPUT inserted.offset\nVALUES (/*value*/1);", []string{"offset"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantSQL := strings.Replace(tc.source, "/*value*/1", "@p1", 1)
			var wantArgs []any
			if tc.name == "D" {
				wantArgs = []any{23}
			}
			params := map[string]any{"value": 23}
			if q, args, err := prepareQueryWithParams(tc.source, params); err != nil || q != wantSQL || !reflect.DeepEqual(args, wantArgs) {
				t.Fatalf("バインド結果 %q %v %v", q, args, err)
			}
			q, args, rows, err := prepareSQLExecution(tc.source, params)
			if err != nil || !rows || q != wantSQL || !reflect.DeepEqual(args, wantArgs) {
				t.Errorf("Query判定=%t、エラー=%v、生成SQL=%q、引数=%v", rows, err, q, args)
			}
			got := generateSQLOutputSchemaFromSource(tc.source)
			want := sqlResultSetOutputSchema(tc.columns, tc.columns != nil)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("生成スキーマ=%v、期待=%v", got, want)
			}
		})
	}
}

func TestR05ReviewClauseAndStatementPositions(t *testing.T) {
	old := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = old })
	for _, tc := range []struct {
		src     string
		rows    bool
		columns []string
	}{
		{"SELECT 1 AS throw ORDER BY throw OFFSET 0 ROWS FETCH NEXT 1 ROW ONLY;", true, []string{"throw"}},
		{"SELECT offset, throw FROM offset AS throw ORDER BY offset OFFSET @skip ROWS FETCH FIRST @take ROWS ONLY", true, []string{"offset", "throw"}},
		{"SELECT 1 throw;", true, nil}, // セミコロン直前でもASなしの別名として有効。
		{"SELECT throw.offset AS offset, throw.[throw] AS [offset]]2] FROM dbo.offset throw", true, []string{"offset", "offset]2"}},
		{"UPDATE throw SET offset = throw + 1 WHERE throw > 0", false, nil},
		{"DELETE FROM throw OUTPUT deleted.offset INTO #sink OUTPUT deleted.throw AS offset WHERE offset=1", true, []string{"offset"}},
		{"SELECT 'THROW 50000, ''msg'', 1' AS offset /* OFFSET /* THROW */ ROWS */ ORDER BY offset OFFSET 0 ROWS", true, []string{"offset"}},
	} {
		q, args, rows, err := prepareSQLExecution(tc.src, nil)
		want := sqlMutationOutputSchema()
		if tc.rows {
			want = sqlResultSetOutputSchema(tc.columns, tc.columns != nil)
		}
		if err != nil || q != tc.src || len(args) != 0 || rows != tc.rows || !reflect.DeepEqual(generateSQLOutputSchemaFromSource(tc.src), want) {
			t.Errorf("文脈の判定またはスキーマが不一致 SQL=%q Query=%v err=%v", tc.src, rows, err)
		}
	}
	for _, src := range []string{
		"THROW;", "; THROW 50000, N'error', 1;",
		"SELECT 1 AS throw; THROW;", "SELECT offset FROM t; THROW 50000, N'error', 1;",
		"SELECT 1 THROW /*番号*/ 50000, N'error', 1", "UPDATE t SET throw=1 THROW @number, @message, @state",
		"SELECT offset FROM t ORDER BY offset OFFSET 0 ROWS FETCH NEXT 1 ROW ONLY SELECT 2",
	} {
		if _, _, _, err := prepareSQLExecution(src, nil); err == nil {
			t.Errorf("未対応文・複数文を受理 %q", src)
		}
	}
}

func TestR05ReviewHTTPColumnsMatchSchema(t *testing.T) {
	// SQL Serverの本体判定を使い、SQLiteで同じ射影を実行して返却列名を独立に得る。
	recorder := &r04SQLiteConnector{path: ":memory:", intColumns: true}
	pool := sql.OpenDB(recorder)
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { db, dbType = oldDB, oldType; pool.Close() })
	file := filepath.Join(t.TempDir(), "select.sql")
	api := APIConfig{SQL: []string{file}}
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"review": api}, filepath.Join(filepath.Dir(file), "api.json"), [32]byte{})
	for _, tc := range []struct {
		src string
		row map[string]any
	}{
		{"SELECT 1 AS throw;", map[string]any{"throw": float64(1)}},
		{"SELECT t.n offset, t.id FROM (SELECT 7 AS n, 1 AS id) AS t;", map[string]any{"offset": float64(7), "id": float64(1)}},
		{"SELECT 1 AS throw; THROW;", nil},
	} {
		writeTestFile(t, file, tc.src)
		recorder.calls = nil
		req := httptest.NewRequest("POST", "/review", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handleRequestWithSnapshot(snapshot, rec, req)
		if tc.row == nil {
			if rec.Code != http.StatusBadRequest || len(recorder.calls) != 0 {
				t.Fatalf("後続文を実行前に拒否できません HTTP=%d 呼出し=%v", rec.Code, recorder.calls)
			}
			continue
		}
		body := decodeTestJSONObject(t, rec.Body.Bytes())
		want := map[string]any{"success": true, "status": float64(200), "result": []any{tc.row}}
		if rec.Code != http.StatusOK || !reflect.DeepEqual(body, want) || !reflect.DeepEqual(recorder.calls, []r04SQLCall{{"Query", 0}}) {
			t.Fatalf("HTTP=%d 結果=%v 呼出し=%v", rec.Code, body, recorder.calls)
		}
		schema, err := generateSQLOutputSchema(api.SQL)
		if err != nil {
			t.Fatal(err)
		}
		if err = validateJSONSchemaValue(schema, body); err != nil {
			t.Fatalf("返却列と生成スキーマが不一致 %v", err)
		}
	}
}

const r06WideDecimal = "12345678901234567890.123456789012345670"

type r06Column struct{ name, typ, input, want string }
type r06Group struct {
	name    string
	columns []r06Column
}

func r06TypeGroups() []r06Group {
	// inputは精度を保った文字列引数。NULLとバイナリの固定リテラルだけ直接CASTする。
	return []r06Group{
		{"整数", []r06Column{
			{"tiny_min", "TINYINT", "0", "0"}, {"tiny_max", "TINYINT", "255", "255"}, {"tiny_null", "TINYINT", "NULL", "NULL"},
			{"small_min", "SMALLINT", "-32768", "-32768"}, {"small_max", "SMALLINT", "32767", "32767"}, {"small_null", "SMALLINT", "NULL", "NULL"},
			{"int_min", "INT", "-2147483648", "-2147483648"}, {"int_max", "INT", "2147483647", "2147483647"}, {"int_null", "INT", "NULL", "NULL"},
			{"big_string", "BIGINT", "9007199254740993", "9007199254740993"}, {"big_null", "BIGINT", "NULL", "NULL"},
		}},
		{"十進数", []r06Column{
			{"dec_neg", "DECIMAL(38,18)", "-" + r06WideDecimal, "-" + r06WideDecimal}, {"dec_zero", "DECIMAL(10,3)", "0", "0.000"},
			{"num_scale", "NUMERIC(12,4)", "-12.3400", "-12.3400"}, {"num_integer", "NUMERIC(8,0)", "12345678", "12345678"}, {"dec_null", "DECIMAL(8,3)", "NULL", "NULL"},
			{"money_neg", "MONEY", "-123456.7800", "-123456.7800"}, {"money_zero", "MONEY", "0", "0.0000"}, {"smallmoney_f", "SMALLMONEY", "0.0100", "0.0100"},
		}},
		{"近似数と真偽", []r06Column{
			{"float_f", "FLOAT(53)", "0.1", "0.1"}, {"real_f", "REAL", "0.1", "0.10000000149011612"},
			{"bit_t", "BIT", "1", "true"}, {"bit_f", "BIT", "0", "false"}, {"bit_null", "BIT", "NULL", "NULL"},
		}},
		{"文字列", []r06Column{
			{"v_text", "VARCHAR(40)", "O'Reilly", "O'Reilly"}, {"v_empty", "VARCHAR(12)", "", ""}, {"v_null", "VARCHAR(12)", "NULL", "NULL"},
			{"nv_text", "NVARCHAR(40)", "山田𠮷😀 O'Reilly\"", "山田𠮷😀 O'Reilly\""}, {"nv_empty", "NVARCHAR(10)", "", ""}, {"nv_null", "NVARCHAR(10)", "NULL", "NULL"},
			{"fixed_v", "CHAR(5)", "ab", "ab   "}, {"fixed_n", "NCHAR(4)", "山", "山   "},
			{"json_obj", "VARCHAR(16)", `{"a":1}`, `{"a":1}`}, {"json_array", "NVARCHAR(16)", "[1]", "[1]"}, {"json_null", "NVARCHAR(8)", "null", "null"},
			{"v_max", "VARCHAR(MAX)", strings.Repeat("a", 8001), strings.Repeat("a", 8001)}, {"nv_max", "NVARCHAR(MAX)", strings.Repeat("山", 4001), strings.Repeat("山", 4001)},
		}},
		{"日時", []r06Column{
			{"date_d", "DATE", "2026-01-02", "2026-01-02T00:00:00.000000000+00:00"},
			{"time_s0", "TIME(0)", "03:04:05", "0001-01-01T03:04:05.000000000+00:00"},
			{"time_s3", "TIME(3)", "03:04:05.120", "0001-01-01T03:04:05.120000000+00:00"},
			{"time_s7", "TIME(7)", "03:04:05.1234560", "0001-01-01T03:04:05.123456000+00:00"},
			{"dt_round", "DATETIME", "2026-01-02T03:04:05.005", "2026-01-02T03:04:05.007000000+00:00"},
			{"sdt_round", "SMALLDATETIME", "2026-01-02T03:04:30", "2026-01-02T03:05:00.000000000+00:00"},
			{"dt2_s0", "DATETIME2(0)", "2026-01-02T03:04:05.8", "2026-01-02T03:04:06.000000000+00:00"},
			{"dt2_s3", "DATETIME2(3)", "2026-01-02T03:04:05.1239", "2026-01-02T03:04:05.124000000+00:00"},
			{"dt2_s7", "DATETIME2(7)", "2026-01-02T03:04:05.1234500", "2026-01-02T03:04:05.123450000+00:00"},
			{"dto_pos", "DATETIMEOFFSET(0)", "2026-01-02T00:04:05+05:45", "2026-01-02T00:04:05.000000000+05:45"},
			{"dto_neg", "DATETIMEOFFSET(3)", "2026-01-02T23:04:05.120-03:30", "2026-01-02T23:04:05.120000000-03:30"},
			{"dto_zero", "DATETIMEOFFSET(7)", "2026-01-02T03:04:05.1234500+00:00", "2026-01-02T03:04:05.123450000+00:00"},
		}},
		{"バイナリとGUID", []r06Column{
			{"bin_empty", "VARBINARY(8)", "0x", ""}, {"bin_null", "VARBINARY(8)", "NULL", "NULL"},
			{"bin_fixed", "BINARY(4)", "0x00FF", "00ff0000"},
			{"guid_zero", "UNIQUEIDENTIFIER", "00000000-0000-0000-0000-000000000000", strings.Repeat("00", 16)},
			{"guid_null", "UNIQUEIDENTIFIER", "NULL", "NULL"},
		}},
	}
}

type r06Observation struct {
	Group, Column, SQLType, DBType, ScanType, Length, Precision, Scale string
	LengthOK, DecimalOK, Nullable, NullableOK                          bool
	GoType                                                             string
	Null                                                               bool
	Value, ByteLength, Hex, Float64Bits                                string
	Match                                                              bool
}

func r06Select(g r06Group) (string, []any) {
	var cols []string
	var args []any
	for _, c := range g.columns {
		expr := c.input
		if expr != "NULL" && !strings.HasPrefix(expr, "0x") {
			args = append(args, c.input)
			expr = fmt.Sprintf("@p%d", len(args))
		}
		cols = append(cols, "CAST("+expr+" AS "+c.typ+") AS ["+c.name+"]")
	}
	return "SELECT " + strings.Join(cols, ", "), args
}
func r06Observe(g string, c r06Column, meta *sql.ColumnType, v any) r06Observation {
	n, nok := meta.Length()
	p, s, dok := meta.DecimalSize()
	nullable, uok := meta.Nullable()
	o := r06Observation{Group: g, Column: meta.Name(), SQLType: c.typ, DBType: meta.DatabaseTypeName(), ScanType: meta.ScanType().String(),
		Length: strconv.FormatInt(n, 10), LengthOK: nok, Precision: strconv.FormatInt(p, 10), Scale: strconv.FormatInt(s, 10), DecimalOK: dok, Nullable: nullable, NullableOK: uok, Null: v == nil, GoType: fmt.Sprintf("%T", v)}
	base, _, _ := strings.Cut(c.typ, "(")
	dbName := base
	if base == "NUMERIC" {
		dbName = "DECIMAL"
	}
	wantType := "string"
	switch base {
	case "TINYINT", "SMALLINT", "INT", "BIGINT":
		wantType = "int64"
	case "FLOAT", "REAL":
		wantType = "float64"
	case "BIT":
		wantType = "bool"
	case "DATE", "TIME", "DATETIME", "SMALLDATETIME", "DATETIME2", "DATETIMEOFFSET":
		wantType = "time.Time"
	case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY", "BINARY", "VARBINARY", "UNIQUEIDENTIFIER":
		wantType = "[]uint8"
	}
	if c.input == "NULL" {
		wantType = "<nil>"
	}
	switch x := v.(type) {
	case nil:
		o.Value = "NULL"
	case string:
		o.Value = x
	case []byte:
		b := bytes.Clone(x)
		o.ByteLength = strconv.Itoa(len(b))
		o.Hex = hex.EncodeToString(b)
		if base == "BINARY" || base == "VARBINARY" || base == "UNIQUEIDENTIFIER" {
			o.Value = o.Hex
		} else {
			o.Value = string(b)
		}
	case int64:
		o.Value = strconv.FormatInt(x, 10)
	case float64:
		o.Value = strconv.FormatFloat(x, 'g', -1, 64)
		o.Float64Bits = fmt.Sprintf("%016x", math.Float64bits(x))
	case bool:
		o.Value = strconv.FormatBool(x)
	case time.Time:
		o.Value = x.Format("2006-01-02T15:04:05.000000000-07:00")
	}
	o.Match = o.Column == c.name && o.DBType == dbName && o.GoType == wantType && o.Value == c.want
	return o
}

func TestR06LiveTypes(t *testing.T) {
	path := os.Getenv("NYANQL_SQLSERVER_TYPES_CONFIG")
	if path == "" {
		t.Skip("専用SQL Serverの型観測は端末から明示的に実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	old := dbType
	defer func() { dbType = old }()
	pool, err := connectDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, end := context.WithTimeout(context.Background(), 50*time.Second)
	defer end()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal("接続取得失敗")
	}
	defer conn.Close()
	var version, edition string
	if err := conn.QueryRowContext(ctx, "SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)) WHERE DB_NAME()=@p1 AND ORIGINAL_LOGIN()=@p2", cfg.DBName, cfg.DBUsername).Scan(&version, &edition); err != nil {
		t.Fatal("専用接続の照合に失敗")
	}
	t.Logf("バージョン %s、エディション %s", version, edition)
	f, err := os.OpenFile(filepath.Join(filepath.Dir(path), "columns.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal("型観測ファイルを作成できません")
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error("型観測ファイルを閉じられません")
		}
	}()
	enc := json.NewEncoder(f)
	for _, g := range r06TypeGroups() {
		t.Run(g.name, func(t *testing.T) {
			q, args := r06Select(g)
			c, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			rows, err := conn.QueryContext(c, q, args...)
			if err != nil {
				var e mssql.Error
				errors.As(err, &e)
				t.Fatalf("SELECT失敗、SQL番号%d、期限超過=%t", e.Number, errors.Is(c.Err(), context.DeadlineExceeded))
			}
			defer rows.Close()
			cols, err := rows.ColumnTypes()
			if err != nil || len(cols) != len(g.columns) || !rows.Next() {
				t.Fatal("列数または先頭行が不正")
			}
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal("型Scanに失敗")
			}
			for i, col := range cols {
				o := r06Observe(g.name, g.columns[i], col, vals[i])
				if err := enc.Encode(o); err != nil {
					t.Fatal("型記録に失敗")
				}
				if !o.Match {
					t.Errorf("%s の型または値が期待と不一致（型観測ファイル参照）", o.Column)
				}
			}
			if rows.Next() || rows.Err() != nil || rows.NextResultSet() || rows.Err() != nil || rows.Close() != nil {
				t.Fatal("読取り完了の確認に失敗")
			}
			t.Logf("%d列を照合", len(cols))
		})
	}
}

// SQLiteはトランザクションの枠だけを提供する。引数検査には固定版SQL Serverドライバを使う。
type r06SQLiteIntRows struct{ driver.Rows }

func (r06SQLiteIntRows) ColumnTypeDatabaseTypeName(int) string { return "INT" }

type r06Meta struct {
	name string
	p, s int64
	ok   bool
}

type r06Connector struct {
	sqlitePath      string // 指定時は別接続から確定行を照合する。
	panicLengthOnce bool   // 2列目のメタデータ取得だけで一度失敗させる。
	closed          int
	meta            []r06Meta
	extra           [][]driver.Value
	metaCalls       int
	t09Exec         func(string, []driver.NamedValue) driver.Result
	execCalls       int
	query           string
	calls           int
	args            []driver.NamedValue
	columns         []string
	row             []driver.Value
}

func (c *r06Connector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }
func (c *r06Connector) Connect(context.Context) (driver.Conn, error) {
	path := c.sqlitePath
	if path == "" {
		path = ":memory:"
	}
	conn, err := c.Driver().Open(path)
	if err != nil {
		return nil, err
	}
	return &r06Conn{conn.(*sqlite3.SQLiteConn), c}, nil
}

type r06Conn struct {
	*sqlite3.SQLiteConn
	probe *r06Connector
}

func (c *r06Conn) CheckNamedValue(v *driver.NamedValue) error {
	return new(mssql.Conn).CheckNamedValue(v)
}
func (c *r06Conn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.probe.execCalls++
	if c.probe.t09Exec != nil {
		return c.probe.t09Exec(q, args), nil
	}
	return c.SQLiteConn.ExecContext(ctx, q, args)
}
func (c *r06Conn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.probe.calls++
	c.probe.query = q
	c.probe.args = append([]driver.NamedValue(nil), args...)
	var rows [][]driver.Value
	if c.probe.row != nil {
		rows = append(rows, c.probe.row)
	}
	rows = append(rows, c.probe.extra...)
	return &r06Rows{c.probe, rows}, nil
}

type r06Rows struct {
	probe *r06Connector
	rows  [][]driver.Value
}

func (r *r06Rows) Columns() []string { return r.probe.columns }
func (r *r06Rows) Close() error      { r.probe.closed++; return nil }
func (r *r06Rows) ColumnTypeLength(i int) (int64, bool) {
	if i == 1 && r.probe.panicLengthOnce {
		r.probe.panicLengthOnce = false
		panic("計測用の非公開型名_CLR_42")
	}
	return 0, false
}
func (r *r06Rows) ColumnTypeDatabaseTypeName(i int) string {
	r.probe.metaCalls++
	if i >= len(r.probe.meta) {
		return ""
	}
	return r.probe.meta[i].name
}
func (r *r06Rows) ColumnTypePrecisionScale(i int) (int64, int64, bool) {
	if i >= len(r.probe.meta) {
		return 0, 0, false
	}
	m := r.probe.meta[i]
	return m.p, m.s, m.ok
}
func (r *r06Rows) Next(dst []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dst, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

// 数値入力の丸めは現状の診断記録。将来維持すべき出力契約とはしない。
func TestR06InputPrecision(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	const src = "SELECT CAST(/*i53*/'0' AS BIGINT) AS i53, CAST(/*i64*/'0' AS BIGINT) AS i64, CAST(/*amount*/'0' AS DECIMAL(38,18)) AS amount;"
	const bound = "SELECT CAST(@p1 AS BIGINT) AS i53, CAST(@p2 AS BIGINT) AS i64, CAST(@p3 AS DECIMAL(38,18)) AS amount;"
	raw := `{"i53":9007199254740993,"i64":9223372036854775807,"amount":` + r06WideDecimal + `}`
	quoted := `{"i53":"9007199254740993","i64":"9223372036854775807","amount":"` + r06WideDecimal + `"}`
	wantStrings := []any{"9007199254740993", "9223372036854775807", r06WideDecimal}
	wantNums := []any{float64(9007199254740992), float64(9223372036854775808), float64(12345678901234567168)}
	r := &r06Connector{columns: []string{"i53", "i64", "amount"}, meta: []r06Meta{{name: "BIGINT"}, {name: "BIGINT"}, {"DECIMAL", 38, 18, true}}}
	prev, kind := db, dbType
	pool := sql.OpenDB(r)
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { db, dbType = prev, kind; pool.Close() })
	file := filepath.Join(dir, "op.sql")
	numericFile := filepath.Join(dir, "numbers.sql")
	writeTestFile(t, file, src)
	writeTestFile(t, numericFile, strings.NewReplacer("/*i53*/'0'", "/*i53*/0", "/*i64*/'0'", "/*i64*/0", "/*amount*/'0'", "/*amount*/0.1").Replace(src))
	check := filepath.Join(dir, "check.js")
	writeTestFile(t, check, `(function(){ const ok = ["i53","i64","amount"].every(k => typeof nyanAllParams[k] === "string"); return {success:ok,status:ok?200:400,error:ok?null:"精密数値には文字列が必要です"}; })()`)
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{
		"op": {SQL: []string{file}}, "numbers": {SQL: []string{numericFile}}, "checked": {SQL: []string{file}, ParamCheck: check},
	}, filepath.Join(dir, "api.json"), [32]byte{})
	call := func(t *testing.T, route, api, payload string) bool {
		t.Helper()
		switch route {
		case "HTTP", "JSON-RPC":
			path, body := "/"+api, payload
			if route == "JSON-RPC" {
				path = "/nyan-rpc"
				body = `{"jsonrpc":"2.0","id":1,"method":"` + api + `","params":` + payload + `}`
			}
			req := httptest.NewRequest("POST", path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			if route == "HTTP" {
				handleRequestWithSnapshot(snapshot, rec, req)
			} else {
				handleJSONRPCWithSnapshot(snapshot, rec, req)
			}
			v := decodeTestJSONObject(t, rec.Body.Bytes())
			if route == "HTTP" {
				if api == "checked" && payload == raw && (rec.Code != http.StatusBadRequest || v["success"] != false) {
					t.Fatalf("明示Checkの拒否応答 HTTP=%d 本文=%v", rec.Code, v)
				}
				return rec.Code == 200 && v["success"] == true
			}
			bodyMap, _ := v["result"].(map[string]any)
			return rec.Code == 200 && bodyMap["success"] == true
		case "内部SQL API":
			// 呼出し元が通常のJSONデコーダを使った場合。内部関数自体はGoのmapを直接受け取る。
			p := decodeTestJSONObject(t, []byte(payload))
			_, err := executeSQLAPIInExecution(context.Background(), api, []string{file}, p, nil)
			return err == nil
		case "nyanRunSQL", "nyanCallMe":
			code := fmt.Sprintf("nyanRunSQL(%q,%s)", file, payload)
			if route == "nyanCallMe" {
				code = fmt.Sprintf("nyanCallMe(Object.assign({api:%q},%s))", api, payload)
			}
			_, err := runScriptWithSnapshot(snapshot, []string{writeTestScript(t, code)}, nil)
			return err == nil
		case "MCP HTTP", "MCP stdio":
			server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: api}}}
			msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + api + `","arguments":` + payload + `}}`
			var v map[string]any
			if route == "MCP HTTP" {
				v = decodeTestJSONObject(t, performTestMCPRequest(t, snapshot, server, msg, "").Body.Bytes())
			} else {
				server.Transport = "stdio"
				state := mcpStdioReady
				v, _ = handleMCPStdioMessage(snapshot, "mcp", server, &state, []byte(msg))
			}
			if v["error"] != nil || v["result"] == nil {
				t.Fatalf("MCPプロトコル応答 %v", v)
			}
			b, err := json.Marshal(v["result"])
			if err != nil {
				t.Fatal(err)
			}
			result := decodeTestJSONObject(t, b)
			if result["isError"] == true {
				if !strings.Contains(fmt.Sprint(result["content"]), "arguments") {
					t.Fatalf("MCP入力検証以外のエラー %v", result)
				}
				return false
			}
			return true
		default:
			t.Fatalf("未知の計測経路 %q", route)
			return false
		}
	}
	assertArgs := func(t *testing.T, before int, want []any) {
		t.Helper()
		if r.calls != before+1 || r.query != bound || len(r.args) != len(want) {
			t.Fatalf("呼出し %d→%d SQL %q 引数 %v", before, r.calls, r.query, r.args)
		}
		for i, a := range r.args {
			if a.Ordinal != i+1 || !reflect.DeepEqual(a.Value, want[i]) {
				t.Errorf("引数%d %T(%v) 期待 %T(%v)", i+1, a.Value, a.Value, want[i], want[i])
			}
		}
	}
	for _, route := range []string{"HTTP", "JSON-RPC", "内部SQL API", "nyanRunSQL", "nyanCallMe", "MCP HTTP", "MCP stdio"} {
		t.Run(route, func(t *testing.T) {
			before := r.calls
			if !call(t, route, "op", quoted) {
				t.Fatal("文字列入力が失敗")
			}
			assertArgs(t, before, wantStrings)
			before = r.calls
			if strings.HasPrefix(route, "MCP") {
				if call(t, route, "op", raw) || r.calls != before {
					t.Fatal("生成したstringスキーマの拒否前にDBへ到達")
				}
				if !call(t, route, "numbers", raw) {
					t.Fatal("数値スキーマでの入力失敗")
				}
			} else if !call(t, route, "op", raw) {
				t.Fatal("比較用数値入力が失敗")
			}
			assertArgs(t, before, wantNums)
		})
	}
	t.Run("内部で型を保ったGo引数", func(t *testing.T) {
		p := map[string]any{"i53": int64(9007199254740993), "i64": int64(math.MaxInt64), "amount": r06WideDecimal}
		before := r.calls
		if _, err := executeSQLAPIInExecution(context.Background(), "op", []string{file}, p, nil); err != nil {
			t.Fatal(err)
		}
		assertArgs(t, before, []any{p["i53"], p["i64"], p["amount"]})
	})
	t.Run("HTTPの明示Check", func(t *testing.T) {
		before := r.calls
		if call(t, "HTTP", "checked", raw) || r.calls != before {
			t.Fatal("Checkが数値を実行前に拒否していません")
		}
		if !call(t, "HTTP", "checked", quoted) {
			t.Fatal("Checkが文字列を誤拒否")
		}
		assertArgs(t, before, wantStrings)
	})
}

func TestR06ExistingDBJSON(t *testing.T) {
	prev := dbType
	t.Cleanup(func() { dbType = prev })
	cols := []string{"object", "array", "jsonNull", "ordinary", "invalid", "spaced", "bytesEmpty", "binary", "digits", "jsonFalse", "stringObject", "stringArray", "stringNull", "null", "empty", "zero", "false"}
	values := []driver.Value{[]byte(`{"a":1}`), []byte("[1]"), []byte("null"), []byte("ab"), []byte("{broken"), []byte(" [1]"), []byte{}, []byte{0xff}, []byte("0"), []byte("false"), `{"a":1}`, "[1]", "null", nil, "", int64(0), false}
	want := `[{"object":{"a":1},"array":[1],"jsonNull":null,"ordinary":"ab","invalid":"{broken","spaced":" [1]","bytesEmpty":"","binary":"�","digits":"0","jsonFalse":"false","stringObject":"{\"a\":1}","stringArray":"[1]","stringNull":"null","null":null,"empty":"","zero":0,"false":false}]`
	for _, kind := range []string{"mysql", "postgres", "sqlite3", "duckdb"} {
		t.Run(kind, func(t *testing.T) {
			dbType = kind
			pool := sql.OpenDB(&r06Connector{columns: cols, row: values, panicLengthOnce: true})
			defer pool.Close()
			rows, err := pool.Query("SELECT")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			got, err := RowsToJSON(rows)
			if err != nil {
				t.Fatal(err)
			}
			var a, b any
			if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("既存出力が不一致 %s", got)
			}
		})
	}
}

func TestR06ProposedValuesFitSchema(t *testing.T) {
	prev := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = prev })
	schema := generateSQLOutputSchemaFromSource("SELECT CAST(1 AS BIGINT) AS value")
	if !reflect.DeepEqual(schema, sqlResultSetOutputSchema([]string{"value"}, true)) {
		t.Fatal("別名のスキーマが不一致")
	}
	for _, sqlText := range []string{"SELECT CAST(1 AS BIGINT) AS value", "SELECT * FROM sample"} {
		s := generateSQLOutputSchemaFromSource(sqlText)
		for _, v := range []any{"9223372036854775807", r06WideDecimal, "-1.0000", "03:04:05.120", "2026-01-02T03:04:05.1234500+00:00", "AP+A", "00112233-4455-6677-8899-aabbccddeeff", `{"a":1}`, "", nil, float64(0), false, 0.10000000149011612} {
			body := map[string]any{"success": true, "status": 200, "result": []any{map[string]any{"value": v}}}
			if err := validateJSONSchemaValue(s, body); err != nil {
				t.Fatalf("仕様案 %v がスキーマに不整合 %v", v, err)
			}
		}
	}
}

// 代表列1行だけを実サーバーから取得し、APIが使うRowsToJSONに通す。
func TestR06LiveJSON(t *testing.T) {
	path := os.Getenv("NYANQL_SQLSERVER_JSON_CONFIG")
	if path == "" {
		t.Skip("専用SQL Serverの製品JSON確認は端末から明示的に実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	prev := dbType
	t.Cleanup(func() { dbType = prev })
	pool, err := connectDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal("専用接続を取得できません")
	}
	defer conn.Close()
	var version, edition string
	if err := conn.QueryRowContext(ctx, "SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)) WHERE DB_NAME()=@p1 AND ORIGINAL_LOGIN()=@p2", cfg.DBName, cfg.DBUsername).Scan(&version, &edition); err != nil {
		t.Fatal("専用DB・ログインを確認できません")
	}
	const q = `SELECT CAST(@p1 AS BIGINT) AS big, CAST(@p2 AS DECIMAL(38,18)) AS amount,
CAST('0.0100' AS SMALLMONEY) AS cash, CAST(@p3 AS UNIQUEIDENTIFIER) AS guid,
CAST(0x00ff AS BINARY(4)) AS fixedbin, CAST(0x AS VARBINARY(4)) AS emptybin,
CAST(NULL AS VARBINARY(4)) AS nullbin, CAST('00010101' AS DATE) AS firstday,
CAST('00:00:00.0000001' AS TIME(7)) AS clocktime, CAST('2026-01-02T23:04:05.120-03:30' AS DATETIMEOFFSET(3)) AS localtime,
CAST('2026-01-02T03:04:05+00:00' AS DATETIMEOFFSET(0)) AS utcstamp, CAST(NULL AS DATETIME2(3)) AS nulltime,
CAST(N'{"字":"𠮷"}' AS NVARCHAR(32)) AS jsontext`
	rows, err := conn.QueryContext(ctx, q, "9223372036854775807", r06WideDecimal, "00112233-4455-6677-8899-AABBCCDDEEFF")
	if err != nil {
		t.Fatal("代表値SELECT失敗")
	}
	defer rows.Close()
	got, err := RowsToJSON(rows)
	if err != nil {
		t.Fatalf("製品JSON変換失敗 %v", err)
	}
	const want = `[{"big":"9223372036854775807","amount":"12345678901234567890.123456789012345670","cash":"0.0100","guid":"00112233-4455-6677-8899-aabbccddeeff","fixedbin":"AP8AAA==","emptybin":"","nullbin":null,"firstday":"0001-01-01","clocktime":"00:00:00.0000001","localtime":"2026-01-02T23:04:05.120-03:30","utcstamp":"2026-01-02T03:04:05+00:00","nulltime":null,"jsontext":"{\"字\":\"𠮷\"}"}]`
	var a, b []map[string]any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatal("代表値のJSON型または値が不一致")
	}
	t.Logf("%s %s、1行%d列の製品JSONが一致", version, edition, len(b[0]))
}

func r06ReadJSON(t *testing.T, c *r06Connector) ([]byte, error) {
	t.Helper()
	pool := sql.OpenDB(c)
	defer pool.Close()
	rows, err := pool.Query("SELECT")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	return RowsToJSON(rows)
}

func TestR06JSONValues(t *testing.T) {
	prev := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = prev })
	zone := func(off int) time.Time { return time.Date(2026, 1, 2, 23, 4, 5, 123450700, time.FixedZone("", off)) }
	for _, tc := range []struct {
		typ  string
		p, s int64
		v    driver.Value
		want any
	}{
		{"TINYINT", 0, 0, int64(255), float64(255)}, {"SMALLINT", 0, 0, int64(-32768), float64(-32768)}, {"INT", 0, 0, int64(-2147483648), float64(-2147483648)},
		{"BIGINT", 0, 0, int64(math.MinInt64), "-9223372036854775808"}, {"BIGINT", 0, 0, int64(math.MaxInt64), "9223372036854775807"}, {"BIGINT", 0, 0, int64(9007199254740993), "9007199254740993"}, {"BIGINT", 0, 0, int64(1), "1"},
		{"DECIMAL", 38, 18, []byte(r06WideDecimal), r06WideDecimal}, {"NUMERIC", 38, 18, []byte("-" + r06WideDecimal), "-" + r06WideDecimal}, {"DECIMAL", 4, 4, []byte("-0.1230"), "-0.1230"}, {"DECIMAL", 4, 4, []byte("0.0000"), "0.0000"}, {"DECIMAL", 3, 0, []byte("120"), "120"},
		{"MONEY", 0, 0, []byte("-123456.7800"), "-123456.7800"}, {"SMALLMONEY", 0, 0, []byte("0.0100"), "0.0100"},
		{"FLOAT", 0, 0, float64(0.1), 0.1}, {"REAL", 0, 0, float64(float32(0.1)), 0.10000000149011612}, {"BIT", 0, 0, true, true}, {"BIT", 0, 0, false, false},
		{"CHAR", 0, 0, "ab   ", "ab   "}, {"NCHAR", 0, 0, "山   ", "山   "}, {"VARCHAR", 0, 0, "null", "null"}, {"NVARCHAR", 0, 0, `{"字":"𠮷"}`, `{"字":"𠮷"}`}, {"NVARCHAR", 0, 0, "", ""},
		{"DATE", 0, 0, time.Time{}, "0001-01-01"}, {"TIME", 0, 0, time.Time{}, "00:00:00"}, {"TIME", 0, 3, time.Date(1, 1, 1, 0, 0, 0, 120000000, time.UTC), "00:00:00.120"}, {"TIME", 0, 7, zone(0), "23:04:05.1234507"},
		{"DATETIME", 0, 0, time.Date(2026, 1, 2, 3, 4, 5, 7000000, time.UTC), "2026-01-02T03:04:05.007"}, {"SMALLDATETIME", 0, 0, time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC), "2026-01-02T03:05:00"},
		{"DATETIME2", 0, 7, zone(9 * 3600), "2026-01-02T23:04:05.1234507"}, {"DATETIME2", 0, 3, time.Time{}, "0001-01-01T00:00:00.000"}, {"DATETIME2", 0, 0, time.Time{}, "0001-01-01T00:00:00"},
		{"DATETIMEOFFSET", 0, 7, zone(20700), "2026-01-02T23:04:05.1234507+05:45"}, {"DATETIMEOFFSET", 0, 7, zone(-12600), "2026-01-02T23:04:05.1234507-03:30"}, {"DATETIMEOFFSET", 0, 7, zone(0), "2026-01-02T23:04:05.1234507+00:00"},
		{"DATE", 0, 0, nil, nil}, {"TIME", 0, 3, nil, nil}, {"SMALLDATETIME", 0, 0, nil, nil}, {"DATETIME", 0, 0, nil, nil}, {"DATETIME2", 0, 0, nil, nil}, {"DATETIMEOFFSET", 0, 7, nil, nil},
		{"BINARY", 0, 0, []byte{0, 255, 0, 0}, "AP8AAA=="}, {"VARBINARY", 0, 0, []byte{0, 255, 128}, "AP+A"}, {"VARBINARY", 0, 0, []byte(`{"a":1}`), "eyJhIjoxfQ=="}, {"VARBINARY", 0, 0, []byte{}, ""}, {"VARBINARY", 0, 0, nil, nil},
		{"UNIQUEIDENTIFIER", 0, 0, []byte{0x33, 0x22, 0x11, 0, 0x55, 0x44, 0x77, 0x66, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}, "00112233-4455-6677-8899-aabbccddeeff"}, {"UNIQUEIDENTIFIER", 0, 0, make([]byte, 16), "00000000-0000-0000-0000-000000000000"}, {"UNIQUEIDENTIFIER", 0, 0, nil, nil},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			hasScale := tc.typ == "DECIMAL" || tc.typ == "NUMERIC" || tc.typ == "TIME" || tc.typ == "DATETIME2" || tc.typ == "DATETIMEOFFSET"
			c := &r06Connector{columns: []string{"v"}, meta: []r06Meta{{tc.typ, tc.p, tc.s, hasScale}}, row: []driver.Value{tc.v}}
			got, err := r06ReadJSON(t, c)
			if err != nil {
				t.Fatal(err)
			}
			var a []map[string]any
			if err := json.Unmarshal(got, &a); err != nil || !reflect.DeepEqual(a, []map[string]any{{"v": tc.want}}) {
				t.Fatalf("製品JSON=%s 期待=%v", got, tc.want)
			}
			if (tc.typ == "BINARY" || tc.typ == "VARBINARY") && tc.v != nil {
				b, err := base64.StdEncoding.DecodeString(a[0]["v"].(string))
				if err != nil || !bytes.Equal(b, tc.v.([]byte)) {
					t.Fatal("Base64復号が元のバイト列と不一致")
				}
			}
		})
	}
}

func TestR06JSONErrorsAndLimits(t *testing.T) {
	prev, limits := dbType, config.SQLResultLimits
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = prev; config.SQLResultLimits = limits })
	for _, m := range []r06Meta{{name: "非公開の型"}, {name: "DECIMAL"}, {"NUMERIC", 0, 0, true}, {"DECIMAL", 39, 0, true}, {"DECIMAL", 3, 4, true}, {"DECIMAL", 3, -1, true}, {name: "TIME"}, {name: "DATETIME2"}, {name: "DATETIMEOFFSET"}, {"TIME", 0, 8, true}, {"DATETIMEOFFSET", 0, -1, true}} {
		for _, row := range [][]driver.Value{nil, {nil}} {
			c := &r06Connector{columns: []string{"非公開の列"}, meta: []r06Meta{m}, row: row}
			got, err := r06ReadJSON(t, c)
			if got != nil || err == nil || !strings.Contains(err.Error(), "結果列1") || strings.Contains(err.Error(), "非公開") {
				t.Fatalf("列定義の拒否 %q %v", got, err)
			}
		}
	}
	for _, tc := range []struct {
		m r06Meta
		v driver.Value
	}{
		{r06Meta{name: "BIGINT"}, "非公開の値"}, {r06Meta{name: "INT"}, int64(math.MaxInt64)}, {r06Meta{name: "NVARCHAR"}, []byte("非公開の値")},
		{r06Meta{name: "UNIQUEIDENTIFIER"}, make([]byte, 15)}, {r06Meta{name: "VARBINARY"}, ""}, {r06Meta{name: "DATE"}, "2026-01-02"},
		{r06Meta{name: "FLOAT"}, math.NaN()}, {r06Meta{name: "REAL"}, math.Inf(-1)}, {r06Meta{name: "FLOAT"}, math.Inf(1)},
		{r06Meta{name: "MONEY"}, []byte("1.2")}, {r06Meta{"DECIMAL", 2, 2, true}, []byte("1.00")}, {r06Meta{"DECIMAL", 3, 1, true}, []byte("000.0")},
		{r06Meta{"DECIMAL", 3, 1, true}, []byte("1e2")}, {r06Meta{"DECIMAL", 3, 1, true}, []byte("1.a")}, {r06Meta{"DECIMAL", 3, 1, true}, []byte("1.00")}, {r06Meta{"DECIMAL", 3, 0, true}, []byte("-")}, {r06Meta{"DECIMAL", 3, 0, true}, float64(1)},
	} {
		c := &r06Connector{columns: []string{"v"}, meta: []r06Meta{tc.m}, row: []driver.Value{nil}, extra: [][]driver.Value{{tc.v}}}
		got, err := r06ReadJSON(t, c)
		if got != nil || err == nil || !strings.Contains(err.Error(), "結果列1") || strings.Contains(err.Error(), "非公開") || c.metaCalls != 1 {
			t.Fatalf("2行目の変換失敗 %q %v メタデータ取得回数%d", got, err, c.metaCalls)
		}
	}
	for _, tc := range []struct {
		typ     string
		v       driver.Value
		encoded string
	}{{"VARBINARY", []byte{0, 255, 0, 0}, `[{"v":"AP8AAA=="}]`}, {"NVARCHAR", "<\"\n", `[{"v":"\u003c\"\n"}]`}} {
		c := &r06Connector{columns: []string{"v"}, meta: []r06Meta{{name: tc.typ}}, row: []driver.Value{tc.v}}
		for _, delta := range []int{0, -1} {
			config.SQLResultLimits = SQLResultLimitsConfig{MaxBytes: len(tc.encoded) + delta}
			got, err := r06ReadJSON(t, c)
			if delta == 0 && (err != nil || string(got) != tc.encoded) || delta < 0 && (err == nil || got != nil || !strings.Contains(err.Error(), "JSON size")) {
				t.Fatalf("変換後の上限 delta=%d %s %v", delta, got, err)
			}
		}
	}
	config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: 1}
	c := &r06Connector{columns: []string{"v"}, meta: []r06Meta{{name: "BIT"}}, row: []driver.Value{true}, extra: [][]driver.Value{{false}}}
	if got, err := r06ReadJSON(t, c); got != nil || err == nil || !strings.Contains(err.Error(), "row count") {
		t.Fatalf("行数上限 %s %v", got, err)
	}
}

func TestR06JSONAcrossRoutes(t *testing.T) {
	resetJavascriptInclude(t)
	prev, kind := db, dbType
	c := &r06Connector{columns: []string{"id", "amount"}, meta: []r06Meta{{name: "BIGINT"}, {"DECIMAL", 38, 18, true}}, row: []driver.Value{int64(math.MaxInt64), []byte(r06WideDecimal)}}
	pool := sql.OpenDB(c)
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { db, dbType = prev, kind; pool.Close() })
	file := filepath.Join(t.TempDir(), "op.sql")
	writeTestFile(t, file, "SELECT id, amount FROM t")
	for _, route := range []string{"HTTP", "JSON-RPC", "内部API", "nyanRunSQL", "nyanCallMe", "MCP-HTTP", "MCP-stdio"} {
		t.Run(route, func(t *testing.T) {
			got, err := r05Route(t, route, []string{file})
			want := []any{map[string]any{"id": "9223372036854775807", "amount": r06WideDecimal}}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("精密文字列の中継 %v %v", got, err)
			}
		})
	}
}

func setupR06PreciseExample(t *testing.T) (*r06Connector, *APIConfigSnapshot) {
	t.Helper()
	resetJavascriptInclude(t)
	prev, kind := db, dbType
	c := &r06Connector{columns: []string{"id", "amount"}, meta: []r06Meta{{name: "BIGINT"}, {"DECIMAL", 38, 18, true}}, row: []driver.Value{int64(math.MaxInt64), []byte(r06WideDecimal)}}
	pool := sql.OpenDB(c)
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { db, dbType = prev, kind; pool.Close() })
	check, err := filepath.Abs("javascript/sqlserver/precise_check.js")
	if err != nil {
		t.Fatal(err)
	}
	file, err := filepath.Abs("sql/sqlserver/precise_values.sql")
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("api.json")
	if err != nil {
		t.Fatal(err)
	}
	return c, newAPIConfigSnapshot(map[string]APIConfig{"precise": {SQL: []string{file}, ParamCheck: check}}, root, [32]byte{})
}

// ドライバは入力にかかわらず同じ1行を返す。実際のバインド引数を別に検査する。
func r06PreciseExampleBody(ok bool) map[string]any {
	if !ok {
		return map[string]any{"success": false, "status": float64(400), "error": "id または amount の書式・範囲が不正です"}
	}
	return map[string]any{"success": true, "status": float64(200), "result": []any{map[string]any{"id": "9223372036854775807", "amount": r06WideDecimal}}}
}

func assertR06PreciseExampleSQL(t *testing.T, c *r06Connector, before int, id, amount any, ok bool) {
	t.Helper()
	wantCalls := 0
	if ok {
		wantCalls = 1
	}
	if c.calls-before != wantCalls || c.execCalls != 0 {
		t.Fatalf("対象SQLのQuery回数=%d（期待%d） Exec回数=%d", c.calls-before, wantCalls, c.execCalls)
	}
	if !ok {
		return
	}
	const bound = "SELECT CAST(@p1 AS BIGINT) AS id, CAST(@p2 AS DECIMAL(38,18)) AS amount;"
	want := []driver.NamedValue{{Ordinal: 1, Value: id}, {Ordinal: 2, Value: amount}}
	if strings.Join(strings.Fields(c.query), " ") != bound || !reflect.DeepEqual(c.args, want) {
		t.Fatalf("生成SQLまたは引数の型・値・順序が不一致 SQL=%s 引数=%#v", c.query, c.args)
	}
}

func TestR06PreciseAPIExample(t *testing.T) {
	c, snapshot := setupR06PreciseExample(t)
	for _, tc := range []struct {
		id, amount any
		ok         bool
	}{
		{"9223372036854775807", r06WideDecimal, true}, {"-9223372036854775808", "-99999999999999999999.999999999999999999", true}, {"0", "0", true}, {"0", "1.2", true},
		{"9223372036854775808", "1.2", false}, {int64(9007199254740993), "1.2", false}, {"-9223372036854775809", "0", false}, {1, "0", false}, {"1", 0.1, false}, {"1e3", "0", false}, {"0", "123456789012345678901", false}, {"0", "0.1234567890123456789", false}, {"0", "+1", false}, {"01", "0", false}, {"0", " 0", false}, {"1\n", "0", false}, {"0", "0\n", false}, {nil, "0", false},
	} {
		before := c.calls
		body, err := json.Marshal(map[string]any{"id": tc.id, "amount": tc.amount})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/precise", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handleRequestWithSnapshot(snapshot, rec, req)
		want := r06PreciseExampleBody(tc.ok)
		if rec.Code != int(want["status"].(float64)) || !reflect.DeepEqual(decodeTestJSONObject(t, rec.Body.Bytes()), want) {
			t.Fatalf("HTTPステータスまたは本文が不一致 %d %s", rec.Code, rec.Body.String())
		}
		assertR06PreciseExampleSQL(t, c, before, tc.id, tc.amount, tc.ok)
	}
}

func TestR06ColumnMetadataPanic(t *testing.T) {
	oldType := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = oldType })
	c := &r06Connector{
		columns: []string{"id", "非公開の列名"}, meta: []r06Meta{{name: "INT"}, {name: "UDT"}},
		panicLengthOnce: true,
	}
	// 0行でも2列目で失敗する。1列目の取得途中の情報を結果として返してはいけない。
	pool := sql.OpenDB(c)
	defer pool.Close()
	rows, err := pool.Query("SELECT")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got, err := RowsToJSON(rows)
	if err == nil || err.Error() != "SQL Serverの結果列情報を取得できません" || got != nil || c.panicLengthOnce || c.metaCalls != 2 {
		t.Fatal("0行のメタデータ異常が安全なエラーに変換されていません")
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	// ColumnTypes本来のエラー（閉じたRows）は固定文へ置き換えない。
	_, wantErr := rows.ColumnTypes()
	if meta, err := sqlServerColumnTypes(rows); meta != nil || wantErr == nil || !errors.Is(err, wantErr) {
		t.Fatal("ColumnTypesの通常エラーが保持されていません")
	}
}

func TestR06ColumnMetadataPanicRoutes(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	files := []string{filepath.Join(dir, "op.sql")}
	writeTestFile(t, files[0], "SELECT 1 AS id, 2 AS n")
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"op": {SQL: files}}, filepath.Join(dir, "api.json"), [32]byte{})
	want := []any{map[string]any{"id": float64(1), "n": float64(2)}}
	for _, route := range []string{"内部SQL API", "MCP stdio"} {
		t.Run(route, func(t *testing.T) {
			logs := captureServiceLogs(t, slog.LevelDebug)
			c := &r06Connector{columns: []string{"id", "n"}, meta: []r06Meta{{name: "INT"}, {name: "INT"}}, row: []driver.Value{int64(1), int64(2)}, panicLengthOnce: true}
			pool := sql.OpenDB(c)
			prev, kind := db, dbType
			db, dbType = pool, "sqlserver"
			t.Cleanup(func() { db, dbType = prev, kind; pool.Close() })
			if route == "内部SQL API" {
				pool.SetMaxOpenConns(1)
				body, err := executeSQLAPIInExecution(context.Background(), "op", files, nil, nil)
				if body != nil || err == nil || !strings.Contains(err.Error(), "SQL Serverの結果列情報を取得できません") || strings.Contains(err.Error(), "計測用の非公開型名") || c.closed != 1 || pool.Stats().InUse != 0 {
					t.Fatal("内部SQL APIが安全なエラーを返すか、失敗したRowsを解放するかの確認に失敗")
				}
				// 同じプールの唯一の接続で次のSQL要求を実行する。取得・実行とも期限付き。
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				execution := &sqlExecution{ctx: ctx}
				defer execution.close()
				body, err = executeSQLAPIInExecution(context.Background(), "op", files, nil, execution)
				if err != nil || execution.commit() != nil || !reflect.DeepEqual(decodeTestJSONObject(t, body)["result"], want) {
					t.Fatal("メタデータ異常後の内部SQL要求が失敗")
				}
			} else {
				server := APIConfig{Type: apiTypeMCP, Transport: "stdio", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "op"}}}
				in := strings.Join([]string{
					`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
					`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
					`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"op"}}`,
					`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"op"}}`,
				}, "\n")
				var out bytes.Buffer
				if err := serveMCPStdio(strings.NewReader(in), &out, snapshot, "test_mcp", server); err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(strings.TrimSpace(out.String()), "\n")
				if len(lines) != 3 || strings.Contains(out.String(), "計測用の非公開型名") {
					t.Fatal("stdioの継続または応答の秘匿に失敗")
				}
				bad := decodeTestJSONObject(t, []byte(lines[1]))
				good := decodeTestJSONObject(t, []byte(lines[2]))
				wantErr := map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Tool execution failed"}}}
				if bad["id"] != float64(2) || bad["error"] != nil || !reflect.DeepEqual(bad["result"], wantErr) {
					t.Fatal("stdioで既存のツールエラーを確認できません")
				}
				success, _ := good["result"].(map[string]any)
				body, _ := success["structuredContent"].(map[string]any)
				if good["id"] != float64(3) || good["error"] != nil || success["isError"] == true || body["success"] != true || !reflect.DeepEqual(body["result"], want) {
					t.Fatal("stdioで後続の正常な行結果を確認できません")
				}
			}
			if c.panicLengthOnce || c.closed != 2 || c.calls != 2 || pool.Stats().InUse != 0 || strings.Contains(logs.String(), "計測用の非公開型名") {
				t.Fatal("後続要求の完了、Rows解放またはログの秘匿に失敗")
			}
		})
	}
}

func TestR06PreciseAPIExampleRoutes(t *testing.T) {
	c, snapshot := setupR06PreciseExample(t)
	api := snapshot.Definitions["precise"]
	schema, err := resolveAPISchema(api)
	if err != nil || schema.InputSource != schemaSourceSQL {
		t.Fatalf("同梱SQLからの入力スキーマ生成に失敗 %v", err)
	}
	properties, _ := schema.Input["properties"].(map[string]any)
	for _, key := range []string{"id", "amount"} {
		field, _ := properties[key].(map[string]any)
		if field["type"] != "string" {
			t.Fatalf("同梱SQLの%sは文字列スキーマではありません", key)
		}
	}
	callMe := writeTestScript(t, `nyanCallMe({api:"precise", id:nyanAllParams.id, amount:nyanAllParams.amount});`)
	direct := writeR06PreciseCaller(t, api.ParamCheck)
	for _, tc := range []struct {
		name, payload      string
		ok, schemaRejected bool
	}{
		{"正常な精密文字列", `{"id":"9223372036854775807","amount":"` + r06WideDecimal + `"}`, true, false},
		{"数値型", `{"id":9007199254740993,"amount":"1.2"}`, false, true},
		{"範囲外文字列", `{"id":"9223372036854775808","amount":"1.2"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateJSONSchemaValue(normalizedMCPInputSchema(schema.Input), decodeTestJSONObject(t, []byte(tc.payload))); (err != nil) != tc.schemaRejected {
				t.Fatalf("MCP入力スキーマ判定=%v", err)
			}
			for _, route := range t09PreciseRoutes {
				t.Run(route, func(t *testing.T) {
					checkR06PreciseRoute(t, route, c, snapshot, callMe, direct, tc.payload, r06PreciseExampleBody(tc.ok), tc.schemaRejected)
				})
			}
		})
	}
}

func assertR06PreciseMCP(t *testing.T, snapshot *APIConfigSnapshot, route, payload string, want map[string]any, schemaRejected bool) {
	t.Helper()
	msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"precise","arguments":` + payload + `}}`
	server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "precise"}}}
	var data []byte
	if route == "MCP HTTP" {
		w := performTestMCPRequest(t, snapshot, server, msg, "")
		if w.Code != http.StatusOK {
			t.Fatalf("MCP HTTPステータス=%d", w.Code)
		}
		data = w.Body.Bytes()
	} else {
		server.Transport = "stdio"
		state := mcpStdioReady
		reply, respond := handleMCPStdioMessage(snapshot, "mcp", server, &state, []byte(msg))
		if !respond {
			t.Fatal("MCP stdio応答なし")
		}
		var err error
		data, err = json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
	}
	var frame struct {
		JSONRPC string
		ID      int
		Error   json.RawMessage
		Result  struct {
			IsError           bool
			Content           []struct{ Type, Text string }
			StructuredContent map[string]any
		}
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatal(err)
	}
	r := frame.Result
	if frame.JSONRPC != "2.0" || frame.ID != 1 || frame.Error != nil || r.IsError != (want["success"] == false) || len(r.Content) != 1 || r.Content[0].Type != "text" {
		t.Fatalf("MCPツール応答=%s", data)
	}
	if schemaRejected {
		if r.Content[0].Text != "Tool arguments did not match the input schema" || r.StructuredContent != nil {
			t.Fatalf("数値型のスキーマ拒否応答=%s", data)
		}
	} else if !reflect.DeepEqual(r.StructuredContent, want) || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(r.Content[0].Text)), want) {
		t.Fatalf("MCPのtext・structuredContentとAPI応答が不一致 %s", data)
	}
}

// 配布READMEの直接呼出し例に、同梱ファイルから関数宣言だけをコピーする。
// API用の判定式は実行せず、検証ロジックの二重管理も避ける。
func writeR06PreciseCaller(t *testing.T, checkPath string) string {
	t.Helper()
	prog, err := parser.ParseFile(nil, checkPath, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range prog.Body {
		if d, ok := stmt.(*ast.FunctionDeclaration); ok && d.Function.Name.Name.String() == "validPreciseValues" {
			return writeTestScript(t, d.Function.Source+`
const {id, amount} = nyanAllParams;
if (!validPreciseValues(id, amount)) throw new Error("精密数値の入力が不正です");
nyanRunSQL("./sql/sqlserver/precise_values.sql", {id, amount});`)
		}
	}
	t.Fatal("同梱のvalidPreciseValues関数が見つかりません")
	return ""
}

// エラー本文自体を試験の失敗出力に書かない。
func r03CheckPrivate(t *testing.T, where, text string) {
	t.Helper()
	if strings.Contains(text, "R03-fixture-") {
		t.Errorf("%sに架空のドライバエラー原文が含まれます", where)
	}
}

func TestR03DriverErrorRoutes(t *testing.T) {
	c, reader := setupR05DB(t)
	dir := t.TempDir()
	file, prior := filepath.Join(dir, "op.sql"), filepath.Join(dir, "prior.sql")
	writeTestFile(t, file, "SELECT 1 AS id")
	writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
	call := fmt.Sprintf("nyanRunSQL(%q)", file)
	js := writeTestScript(t, call+`; ({success:true,status:200,result:{}})`)
	snap := newAPIConfigSnapshot(map[string]APIConfig{
		"op": {SQL: []string{file}}, "script": {Script: js},
		"check": {ParamCheck: js, SQL: []string{file}},
		"out":   {Script: writeTestScript(t, "({success:true,status:200})"), OutCheck: js},
	}, filepath.Join(dir, "api.json"), [32]byte{})
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			logs := captureServiceLogs(t, level)
			for _, route := range []string{"HTTP", "JSON-RPC", "HTTP-JS", "JSON-RPC-JS", "paramCheck", "outCheck", "内部API", "nyanRunSQL", "nyanCallMe", "MCP-HTTP", "MCP-stdio", "Push", "スケジュール"} {
				t.Run(route, func(t *testing.T) {
					logs.Reset()
					c.faultAt, c.calls, c.count = "query", nil, 1
					switch route {
					case "HTTP", "HTTP-JS", "JSON-RPC", "JSON-RPC-JS", "paramCheck", "outCheck":
						api := "op"
						if strings.HasSuffix(route, "-JS") {
							api = "script"
						} else if route == "paramCheck" {
							api = "check"
						} else if route == "outCheck" {
							api = "out"
						}
						rec := httptest.NewRecorder()
						if strings.HasPrefix(route, "JSON-RPC") {
							req := httptest.NewRequest("POST", "/nyan-rpc", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{}}`, api)))
							req.Header.Set("Content-Type", "application/json")
							handleJSONRPCWithSnapshot(snap, rec, req)
							body := decodeTestJSONObject(t, rec.Body.Bytes())
							e, _ := body["error"].(map[string]any)
							if rec.Code != http.StatusInternalServerError || body["id"] != float64(1) || body["result"] != nil || e["code"] != float64(-32603) || e["data"] == nil {
								t.Fatal("RPCエラーの形式が異なります")
							}
						} else {
							req := httptest.NewRequest("POST", "/"+api, strings.NewReader("{}"))
							req.Header.Set("Content-Type", "application/json")
							handleRequestWithSnapshot(snap, rec, req)
							body := decodeTestJSONObject(t, rec.Body.Bytes())
							if rec.Code != 500 || body["success"] != false || body["error"] == nil || body["result"] != nil {
								t.Fatal("HTTPエラーの形式が異なります")
							}
						}
						r03CheckPrivate(t, "応答", rec.Body.String())
					case "内部API":
						body, err := executeSQLAPI("op", []string{file}, nil)
						if body != nil || err == nil {
							t.Fatal("SQL失敗時の部分応答")
						}
						r03CheckPrivate(t, "内部エラー", err.Error())
					case "nyanRunSQL", "nyanCallMe":
						fn := call
						if route == "nyanCallMe" {
							fn = "nyanCallMe({api:'op'})"
						}
						script := fmt.Sprintf("nyanRunSQL(%q); try {%s} catch(e) {nyanAllParams.caught=String(e)}; ({success:true})", prior, fn)
						params := map[string]any{}
						body, err := runScriptWithSnapshot(snap, []string{writeTestScript(t, script)}, params)
						caught, _ := params["caught"].(string)
						var n int
						if body != "" || err == nil || caught == "" || reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 0 {
							t.Fatal("捕捉後の先行書込みがロールバックされません")
						}
						r03CheckPrivate(t, "JS捕捉例外", caught)
						r03CheckPrivate(t, "共有トランザクションのエラー", err.Error())
					case "MCP-HTTP", "MCP-stdio":
						server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "op"}}}
						msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"op","arguments":{}}}`
						var body map[string]any
						if route == "MCP-HTTP" {
							body = decodeTestJSONObject(t, performTestMCPRequest(t, snap, server, msg, "").Body.Bytes())
						} else {
							server.Transport = "stdio"
							state := mcpStdioReady
							body, _ = handleMCPStdioMessage(snap, "mcp", server, &state, []byte(msg))
						}
						b, err := json.Marshal(body)
						if err != nil {
							t.Fatal(err)
						}
						m := decodeTestJSONObject(t, b)
						want := map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Tool execution failed"}}}
						if m["id"] != float64(1) || m["error"] != nil || !reflect.DeepEqual(m["result"], want) {
							t.Fatal("MCPツールエラーの形式が異なります")
						}
						r03CheckPrivate(t, "MCP応答", string(b))
					case "Push":
						performPush(snap, APIConfig{Push: "op"}, nil)
						if !strings.Contains(logs.String(), "push_api_failed") {
							t.Fatal("Pushの失敗記録がありません")
						}
					case "スケジュール":
						body, err := runScheduleScriptWithSnapshot(snap, scheduleJobConfig{scriptPath: js}, map[string]any{})
						if body != "" || err == nil {
							t.Fatal("スケジュールの失敗が伝播しません")
						}
						r03CheckPrivate(t, "ジョブのエラー", err.Error())
					}
					want := []string{"Query"}
					if route == "nyanCallMe" || route == "nyanRunSQL" {
						want = []string{"Exec", "Query"}
					}
					if !reflect.DeepEqual(c.calls, want) || db.Stats().InUse != 0 {
						t.Fatal("呼出し回数または接続解放に不一致")
					}
					if route == "HTTP" && level == slog.LevelDebug && !strings.Contains(logs.String(), "error_detail") {
						t.Fatal("デバッグの診断項目がありません")
					}
					r03CheckPrivate(t, "ログ", logs.String())
					switch route {
					case "HTTP", "JSON-RPC", "内部API", "nyanRunSQL", "nyanCallMe", "MCP-HTTP", "MCP-stdio":
						c.faultAt = ""
						if got, err := r05Route(t, route, []string{file}); err != nil || got == nil || db.Stats().InUse != 0 {
							t.Fatal("同じプールで後続の正常要求が失敗")
						}
					}
				})
			}
		})
	}
}

func TestR03DriverErrorOperations(t *testing.T) {
	c, _ := setupR05DB(t)
	dir := t.TempDir()
	file, prior := filepath.Join(dir, "op.sql"), filepath.Join(dir, "prior.sql")
	writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
	for _, op := range []string{"begin", "exec", "affected", "next", "close", "commit"} {
		t.Run(op, func(t *testing.T) {
			q := "SELECT 1 AS id"
			if op == "exec" || op == "affected" {
				q = "UPDATE t SET n=1"
			}
			writeTestFile(t, file, q)
			c.faultAt, c.closed, c.count = op, 0, 1
			files := []string{file}
			if op == "begin" || op == "commit" {
				files = []string{prior, file}
			}
			body, err := executeSQLAPI("op", files, nil)
			if err == nil || body != nil || db.Stats().InUse != 0 {
				t.Fatal("エラー伝播・接続解放に失敗")
			}
			if (op == "next" || op == "close") && c.closed != 1 {
				t.Fatal("Rowsが閉じられません")
			}
			r03CheckPrivate(t, "SQL操作エラー", err.Error())
			c.faultAt = ""
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			execution := &sqlExecution{ctx: ctx}
			defer execution.close()
			next, err := executeSQLAPIInExecution(context.Background(), "op", []string{file}, nil, execution)
			if err != nil || execution.commit() != nil || !bytes.Contains(next, []byte(`"success":true`)) {
				t.Fatal("同じプールで後続の要求が失敗")
			}
		})
	}
}

func TestR03DriverErrorClassification(t *testing.T) {
	c, _ := setupR05DB(t)
	private := errors.New("R03-fixture-unknown")
	server := &mssql.Error{Number: 2628, Message: "R03-fixture-input"}
	for _, tc := range []struct {
		input  error
		number int32
		kinds  []error
	}{
		{private, 0, nil}, {server, 2628, nil},
		{errors.Join(private, context.Canceled, context.DeadlineExceeded, driver.ErrBadConn), 0, []error{context.Canceled, context.DeadlineExceeded, driver.ErrBadConn}},
	} {
		got := sqlDriverError(tc.input)
		var diag *sqlServerExecutionError
		var raw *mssql.Error
		if !errors.As(got, &diag) || diag.number != tc.number || errors.As(got, &raw) || errors.Is(got, private) {
			t.Fatal("安全な診断情報の分離に失敗")
		}
		r03CheckPrivate(t, "診断", got.Error())
		for _, k := range tc.kinds {
			if !errors.Is(got, k) {
				t.Fatal("既知のエラー種別が失われました")
			}
		}
		if len(diag.causes) != len(tc.kinds) {
			t.Fatal("元のエラーにない種別を追加しました")
		}
	}
	login := safeSQLServerError(mssql.Error{Number: 18456, Message: "R03-fixture-login"})
	if sqlDriverError(fmt.Errorf("R03-fixture-wrap: %w", login)) != login {
		t.Fatal("接続時のエラー分類が変わりました")
	}
	file := filepath.Join(t.TempDir(), "op.sql")
	writeTestFile(t, file, "UPDATE t SET n=1")
	c.faultAt = "exec"
	_, err := executeSQLAPI("op", []string{file}, nil)
	var diag *sqlServerExecutionError
	if !errors.As(err, &diag) || diag.number != 2627 || !reflect.DeepEqual(c.calls, []string{"Exec"}) {
		t.Fatal("内部APIのエラー番号または書込みの呼出し回数が不一致")
	}
	for _, kind := range []string{"mysql", "postgres", "sqlite3", "duckdb"} {
		dbType = kind
		_, err := executeSQLAPI("op", []string{file}, nil)
		if sqlDriverError(private) != private || err == nil || err.Error() != "failed to execute SQL statement for API op: "+c.fault("exec").Error() {
			t.Errorf("%sの既存の実行エラーが変わりました", kind)
		}
	}
}

func TestR03DriverBadConn(t *testing.T) {
	c, _ := setupR05DB(t)
	file := filepath.Join(t.TempDir(), "op.sql")
	writeTestFile(t, file, "SELECT 1 AS id")
	c.faultAt = "bad-conn-query"
	// DB.Queryに元からある安全な読取り再試行はdatabase/sql自身が行う。
	if _, err := executeSQLAPI("op", []string{file}, nil); err != nil || c.connections != 2 || !reflect.DeepEqual(c.calls, []string{"Query", "Query"}) {
		t.Fatal("接続破棄後の読取り再試行が変わりました")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	e := &sqlExecution{ctx: ctx}
	defer e.close()
	c.faultAt, c.calls = "bad-conn-exec", nil
	_, err := e.Exec("UPDATE t SET n=1")
	if !errors.Is(err, driver.ErrBadConn) || !errors.Is(e.commit(), driver.ErrBadConn) || !reflect.DeepEqual(c.calls, []string{"Exec"}) {
		t.Fatal("共有トランザクションの書込み失敗を再実行または成功扱いしました")
	}
	r03CheckPrivate(t, "接続障害", err.Error())
}

// 仮想時計内で本番の30秒をそのまま進める。取消し伝播が壊れた場合にも監視期限で終了する。
func waitForR03SQL(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(90 * time.Second):
		return errors.New("試験の監視期限を超過")
	}
}

func TestR03SQLDeadline(t *testing.T) {
	for _, stage := range []string{"Pool", "Begin", "Query", "Exec", "Output", "Next", "Batch", "ShortParent", "AlreadyCanceled"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, reader := setupR05DB(t)
				c.count = 1
				base := time.Now()
				parent, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				want := base.Add(30 * time.Second)
				if stage == "ShortParent" {
					var stop context.CancelFunc
					parent, stop = context.WithTimeout(parent, 3*time.Second)
					defer stop()
					want = base.Add(3 * time.Second)
				}
				if stage == "AlreadyCanceled" {
					cancel()
				}
				dir := t.TempDir()
				file, prior := filepath.Join(dir, "op.sql"), filepath.Join(dir, "prior.sql")
				writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
				q := "SELECT 1 AS id"
				switch stage {
				case "Exec":
					q = "UPDATE t SET n=1"
				case "Output":
					q = "INSERT t OUTPUT inserted.id VALUES(1)"
				}
				writeTestFile(t, file, q)
				files := []string{file}
				if stage == "Batch" || stage == "Begin" {
					files = []string{prior, file}
				}
				var observed []string
				c.observe = func(ctx context.Context, op, q string) error {
					d, ok := ctx.Deadline()
					if !ok || !d.Equal(want) {
						t.Errorf("%sの期限が共通期限と異なります", op)
					}
					observed = append(observed, op)
					if stage == "Batch" && op == "Exec" {
						<-time.After(4 * time.Second)
					}
					if op == stage || op == "Query" && (stage == "Output" || stage == "Batch" || stage == "ShortParent") {
						return waitForR03SQL(ctx)
					}
					return nil
				}
				var held *sql.Conn
				if stage == "Pool" {
					var err error
					held, err = db.Conn(parent)
					if err != nil {
						t.Fatal(err)
					}
					defer held.Close()
				}
				body, err := executeSQLAPIInExecution(parent, "op", files, nil, nil)
				cause := context.DeadlineExceeded
				if stage == "AlreadyCanceled" {
					cause = context.Canceled
				}
				if body != nil || !errors.Is(err, cause) {
					t.Fatalf("失敗種別または部分結果が不正 err=%v", err)
				}
				if stage != "AlreadyCanceled" && !time.Now().Equal(want) {
					t.Fatalf("SQLの取消し開始が想定期限と異なります")
				}
				wantOps := map[string][]string{"Begin": {"Begin"}, "Query": {"Query"}, "Exec": {"Exec"}, "Output": {"Query"}, "Next": {"Query", "Next"}, "Batch": {"Begin", "Exec", "Query"}, "ShortParent": {"Query"}}
				if !reflect.DeepEqual(observed, wantOps[stage]) {
					t.Fatalf("ドライバの呼出し=%v", observed)
				}
				if stage == "Next" && c.closed != 1 {
					t.Fatal("部分行の取得後にRowsが閉じられません")
				}
				if held != nil {
					held.Close()
				}
				synctest.Wait()
				if db.Stats().InUse != 0 {
					t.Fatal("接続が解放されません")
				}
				var n int
				if reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 0 {
					t.Fatal("先行書込みが残っています")
				}
				c.observe = nil
				if body, err := executeSQLAPI("op", []string{file}, nil); err != nil || body == nil {
					t.Fatal("同じプールでの後続要求が失敗")
				}
			})
		})
	}
}

func TestR03SQLScopeSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, reader := setupR05DB(t)
		dir := t.TempDir()
		c.count = 1
		prior := filepath.Join(dir, "prior.sql")
		writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
		file := filepath.Join(dir, "op.sql")
		// DB取得前に親の時間が進んでも、SQLを初めて使った時点から30秒。
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		execution := &sqlExecution{ctx: parent}
		defer execution.close()
		js := writeTestScript(t, "({success:true,status:200})")
		if _, err := runScriptInExecution(parent, nil, []string{js}, map[string]any{}, APIRuntimeConfig{}, false, execution); err != nil || execution.sqlCtx != nil || db.Stats().InUse != 0 {
			t.Fatal("SQLを使わないJSがSQLの期限または接続を作りました")
		}
		<-time.After(time.Minute)
		if _, err := execution.Exec("INSERT INTO saved VALUES(1)"); err != nil {
			t.Fatal(err)
		}
		d, _ := execution.sqlCtx.Deadline()
		if !d.Equal(time.Now().Add(30 * time.Second)) {
			t.Fatal("共有SQLの期限の開始時刻が不正")
		}
		if err := execution.commit(); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			q     string
			multi bool
			calls []string
		}{
			{"SELECT 1 AS id", false, []string{"Query"}},
			{"UPDATE t SET n=1", false, []string{"Exec"}},
			{"INSERT t OUTPUT inserted.id VALUES(1)", false, []string{"Query"}},
			{"SELECT 1 AS id", true, []string{"Exec", "Query"}},
		} {
			files := []string{file}
			if tc.multi {
				files = []string{prior, file}
			}
			writeTestFile(t, file, tc.q)
			c.calls = nil
			var seen context.Context
			c.observe = func(ctx context.Context, op, q string) error {
				if seen == nil {
					seen = ctx
				}
				if ctx != seen {
					t.Fatal("同じSQL実行のcontextが変わりました")
				}
				d, ok := ctx.Deadline()
				if !ok || !d.Equal(time.Now().Add(30*time.Second)) {
					t.Fatal("独立した後続要求の期限が不正")
				}
				return nil
			}
			body, err := executeSQLAPIInExecution(parent, "op", files, nil, nil)
			if err != nil || !bytes.Contains(body, []byte(`"success":true`)) || !reflect.DeepEqual(tc.calls, c.calls) || seen.Err() != context.Canceled || db.Stats().InUse != 0 {
				t.Fatal("正常応答・実行方法・タイマー解放が不正")
			}
		}
		var n int
		if reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 2 {
			t.Fatal("期限内の共有・複数SQLの確定に失敗")
		}
		for _, kind := range []string{"mysql", "postgres", "sqlite3", "duckdb"} {
			dbType = kind
			c.observe = func(ctx context.Context, op, q string) error {
				if _, ok := ctx.Deadline(); ok {
					t.Fatalf("%sにSQL期限が追加されました", kind)
				}
				return nil
			}
			if _, err := executeSQLAPI("op", []string{file}, nil); err != nil {
				t.Fatal(err)
			}
			e := &sqlExecution{ctx: parent}
			_, err := e.Exec("UPDATE t SET n=1")
			e.close()
			if err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestR03SQLSharedTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, reader := setupR05DB(t)
		dir := t.TempDir()
		prior, wait := filepath.Join(dir, "prior.sql"), filepath.Join(dir, "wait.sql")
		writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
		writeTestFile(t, wait, "SELECT 1 AS id")
		root := writeTestScript(t, `nyanCallMe({api:'prior'}); try {nyanCallMe({api:'child'})}catch(e){nyanAllParams.caught=true}; try{nyanCallMe({api:'prior'})}catch(e){}; ({success:true,status:200})`)
		child := writeTestScript(t, `nyanCallMe({api:'grandchild'})`)
		snap := newAPIConfigSnapshot(map[string]APIConfig{"prior": {SQL: []string{prior}, Push: "notify"}, "notify": {SQL: []string{prior}}, "child": {Script: child}, "grandchild": {SQL: []string{wait}}}, filepath.Join(dir, "api.json"), [32]byte{})
		deadline := time.Now().Add(30 * time.Second)
		c.observe = func(ctx context.Context, op, q string) error {
			if d, ok := ctx.Deadline(); !ok || !d.Equal(deadline) {
				t.Fatal("子・孫の共通SQL期限が不正")
			}
			if op == "Exec" {
				<-time.After(3 * time.Second)
			}
			if op == "Query" {
				return waitForR03SQL(ctx)
			}
			return nil
		}
		params := map[string]any{}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		body, err := runScriptInExecutionWithTimeout(ctx, snap, []string{root}, params, APIRuntimeConfig{}, false, nil, 0)
		synctest.Wait()
		var n int
		if body != "" || !errors.Is(err, context.DeadlineExceeded) || params["caught"] != true || !reflect.DeepEqual(c.calls, []string{"Exec", "Query"}) || reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 0 || db.Stats().InUse != 0 {
			t.Fatalf("期限超過後の捕捉・ROLLBACK・Push抑止・接続解放に失敗 err=%v", err)
		}
	})
}

func TestR03SQLRequestCancellation(t *testing.T) {
	for _, route := range []string{"HTTP", "JSON-RPC", "MCP-HTTP", "HTTP-paramCheck", "HTTP-outCheck", "HTTP-getter-paramCheck", "HTTP-getter-outCheck", "孫API", "Push"} {
		t.Run(route, func(t *testing.T) {

			c, reader := setupR05DB(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			file, prior := filepath.Join(dir, "op.sql"), filepath.Join(dir, "prior.sql")
			writeTestFile(t, file, "INSERT t OUTPUT inserted.id VALUES(1)")
			writeTestFile(t, prior, "INSERT INTO saved VALUES(1)")
			check := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); ({success:true,status:200})`, file))
			if strings.Contains(route, "getter") {
				check = writeTestScript(t, fmt.Sprintf(`({get success(){nyanRunSQL(%q);return true}, status:200})`, file))
			}
			def := APIConfig{SQL: []string{file}}
			switch route {
			case "HTTP-paramCheck", "HTTP-getter-paramCheck":
				def.ParamCheck = check
			case "HTTP-outCheck", "HTTP-getter-outCheck":
				def.Script = writeTestScript(t, `({success:true,status:200})`)
				def.SQL = nil
				def.OutCheck = check
			case "孫API":
				def = APIConfig{Script: writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); nyanCallMe({api:"child"})`, prior))}
			}
			snap := newAPIConfigSnapshot(map[string]APIConfig{"op": def, "child": {Script: writeTestScript(t, `nyanCallMe({api:"grand"})`)}, "grand": {SQL: []string{file}}}, filepath.Join(dir, "api.json"), [32]byte{})
			c.observe = func(sqlCtx context.Context, stage, _ string) error {
				d, ok := sqlCtx.Deadline()
				want, _ := ctx.Deadline()
				if !ok || !d.Equal(want) {
					t.Error("親の短い期限が渡っていません")
				}
				if stage == "Query" {
					cancel()
					select {
					case <-sqlCtx.Done():
						return sqlCtx.Err()
					case <-time.After(time.Second):
						return errors.New("試験の監視期限超過")
					}
				}
				return nil
			}
			path, body := "/op", "{}"
			server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", ProtocolVersions: []string{mcpProtocolVersion20251125}, Tools: []MCPToolConfig{{API: "op"}}}
			switch route {
			case "JSON-RPC":
				path, body = "/nyan-rpc", `{"jsonrpc":"2.0","id":1,"method":"op","params":{}}`
			case "MCP-HTTP":
				path, body = "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"op","arguments":{}}}`
			}
			req := httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			switch route {
			case "JSON-RPC":
				handleJSONRPCWithSnapshot(snap, rec, req)
				v := decodeTestJSONObject(t, rec.Body.Bytes())
				e, _ := v["error"].(map[string]any)
				if rec.Code != 500 || e["code"] != float64(-32603) || v["result"] != nil {
					t.Fatal("RPCエラー応答が不正")
				}
			case "MCP-HTTP":
				req.Header.Set("Accept", "application/json, text/event-stream")
				req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
				handleMCPRequestWithSnapshot(snap, rec, req, "test_mcp", server)
				v := decodeTestJSONObject(t, rec.Body.Bytes())
				m, _ := v["result"].(map[string]any)
				if rec.Code != 200 || m["isError"] != true || m["structuredContent"] != nil {
					t.Fatal("MCPツールエラーが不正")
				}
			case "Push":
				logs := captureServiceLogs(t, slog.LevelInfo)
				performPushContext(ctx, snap, APIConfig{Push: "op"}, nil)
				if !strings.Contains(logs.String(), "push_api_failed") {
					t.Fatal("Pushの失敗が記録されません")
				}
			default:
				handleRequestWithSnapshot(snap, rec, req)
				v := decodeTestJSONObject(t, rec.Body.Bytes())
				if rec.Code != 500 || v["success"] != false || v["result"] != nil {
					t.Fatal("HTTPの取消し応答が不正")
				}
			}
			want := []string{"Query"}
			if route == "孫API" {
				want = []string{"Exec", "Query"}
			}
			waitCtx, stop := context.WithTimeout(context.Background(), time.Second)
			defer stop()
			conn, err := db.Conn(waitCtx)
			if err != nil {
				t.Fatal("取消し後の接続を取得できません")
			}
			conn.Close()
			var n int
			if !reflect.DeepEqual(c.calls, want) || db.Stats().InUse != 0 || ctx.Err() != context.Canceled || reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 0 {
				t.Fatal("親の途中取消し、呼出し回数、接続解放またはROLLBACKに失敗")
			}
		})
	}
}

func TestR03SQLIndependentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := setupR05DB(t)
		db.SetMaxOpenConns(2)
		arrived, resume := make(chan struct{}), make(chan struct{})
		c.observe = func(ctx context.Context, op, q string) error {
			if op == "Query" && strings.Contains(q, "keep") {
				close(arrived)
				select {
				case <-resume:
					return ctx.Err()
				case <-time.After(time.Minute):
					return errors.New("別要求の監視期限")
				}
			}
			if op == "Exec" {
				return waitForR03SQL(ctx)
			}
			return nil
		}
		dir := t.TempDir()
		keep, bad := filepath.Join(dir, "keep.sql"), filepath.Join(dir, "bad.sql")
		writeTestFile(t, keep, "SELECT 1 AS keep")
		writeTestFile(t, bad, "UPDATE t SET n=1")
		done := make(chan error, 1)
		go func() { _, err := executeSQLAPI("keep", []string{keep}, nil); done <- err }()
		select {
		case <-arrived:
		case <-time.After(time.Minute):
			t.Fatal("別要求が開始しません")
		}
		short, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := executeSQLAPIInExecution(short, "bad", []string{bad}, nil, nil)
		close(resume)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("短い要求がタイムアウトしません")
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal("別要求が巻き込まれました")
			}
		case <-time.After(time.Minute):
			t.Fatal("別要求が終了しません")
		}
		if db.Stats().InUse != 0 || c.connections != 2 {
			t.Fatal("並行要求の接続管理に失敗")
		}
	})
}

func TestR03SQLBackgroundDeadlines(t *testing.T) {
	for _, route := range []string{"MCP-stdio", "schedule"} {
		t.Run(route, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := setupR05DB(t)
				file := filepath.Join(t.TempDir(), "op.sql")
				writeTestFile(t, file, "SELECT 1 AS id")
				snap := newAPIConfigSnapshot(map[string]APIConfig{"op": {SQL: []string{file}}}, "", [32]byte{})
				start := time.Now()
				c.observe = func(ctx context.Context, stage, _ string) error {
					d, ok := ctx.Deadline()
					if !ok || !d.Equal(start.Add(30*time.Second)) {
						t.Fatal("HTTP要求のない入口にSQL期限がありません")
					}
					if stage == "Query" {
						return waitForR03SQL(ctx)
					}
					return nil
				}
				if route == "schedule" {
					job := scheduleJobConfig{scriptPath: writeTestScript(t, fmt.Sprintf("nyanRunSQL(%q)", file))}
					body, err := runScheduleScriptWithSnapshot(snap, job, map[string]any{})
					if body != "" || !errors.Is(err, context.DeadlineExceeded) {
						t.Fatal("スケジュールのSQL期限が伝播しません")
					}
				} else {
					server := APIConfig{Type: apiTypeMCP, Transport: "stdio", Tools: []MCPToolConfig{{API: "op"}}}
					state := mcpStdioReady
					v, _ := handleMCPStdioMessage(snap, "test_mcp", server, &state, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"op"}}`))
					raw, _ := json.Marshal(v["result"])
					m := decodeTestJSONObject(t, raw)
					if v["error"] != nil || m["isError"] != true || m["structuredContent"] != nil {
						t.Fatal("stdioのツールエラーが不正")
					}
				}
				synctest.Wait()
				if db.Stats().InUse != 0 || !reflect.DeepEqual(c.calls, []string{"Query"}) {
					t.Fatalf("SQL取消し後の使用中接続=%d 呼出し=%v", db.Stats().InUse, c.calls)
				}
			})
		})
	}
}

func TestR03SQLAmbiguousWrite(t *testing.T) {
	c, _ := setupR05DB(t)
	path := filepath.Join(t.TempDir(), "write.sql")
	for _, tc := range []struct{ q, method string }{{"UPDATE t SET n=1", "Exec"}, {"UPDATE t SET n=1 OUTPUT inserted.id", "Query"}} {
		writeTestFile(t, path, tc.q)
		c.calls = nil
		c.observe = func(context.Context, string, string) error { return io.ErrUnexpectedEOF }
		body, err := executeSQLAPI("op", []string{path}, nil)
		if err == nil || body != nil || errors.Is(err, driver.ErrBadConn) || !reflect.DeepEqual(c.calls, []string{tc.method}) {
			t.Fatal("送信後の応答途絶を模擬した書込みが成功または再実行されました")
		}
	}
}

func TestR03SQLCheckTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := setupR05DB(t)
		file := filepath.Join(t.TempDir(), "op.sql")
		writeTestFile(t, file, "SELECT 1 AS id")
		snap := newAPIConfigSnapshot(map[string]APIConfig{"op": {SQL: []string{file}}}, "", [32]byte{})
		c.observe = func(ctx context.Context, stage, _ string) error {
			if stage == "Query" {
				return waitForR03SQL(ctx)
			}
			return nil
		}
		for _, js := range []string{fmt.Sprintf("nyanRunSQL(%q)", file), "nyanCallMe({api:'op'})"} {
			ok, code, _, body, err := runCheckScriptInExecution(context.Background(), snap, writeTestScript(t, js), nil, nil, nil)
			if ok || code != 500 || body != "" || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("単独チェックJSからのSQL期限を識別できません")
			}
		}
	})
}

func TestR03SQLDeadlineBeforeCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, reader := setupR05DB(t)
		e := &sqlExecution{ctx: context.Background()}
		defer e.close()
		if _, err := e.Exec("INSERT INTO saved VALUES(1)"); err != nil {
			t.Fatal(err)
		}
		// JSが制御を返すまでSQLを一度も呼ばずに期限が過ぎた場合を再現。
		<-time.After(31 * time.Second)
		synctest.Wait()
		if db.Stats().InUse != 0 {
			t.Fatal("JSの終了を待つ間も期限切れのConnがプールを占有しています")
		}
		other, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		file := filepath.Join(t.TempDir(), "next.sql")
		writeTestFile(t, file, "SELECT 1 AS id")
		if _, err := executeSQLAPIInExecution(other, "next", []string{file}, nil, nil); err != nil {
			t.Fatal("元のJSが戻る前の後続要求が失敗")
		}
		if e.failure != nil || e.ctx.Err() != nil || !errors.Is(e.commit(), context.DeadlineExceeded) {
			t.Fatal("SQLの成功後に期限切れとなったTxを確定しようとしました")
		}
		if _, err := e.Exec("UPDATE t SET n=1"); !errors.Is(err, context.DeadlineExceeded) || !reflect.DeepEqual(c.calls, []string{"Exec", "Query"}) {
			t.Fatal("期限後に新しいSQLを開始しました")
		}
		e.close()
		synctest.Wait()
		var n int
		if reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&n) != nil || n != 0 || db.Stats().InUse != 0 {
			t.Fatal("期限後のROLLBACK・接続解放に失敗")
		}
	})
}

func TestR03SharedBeginFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"通常エラー", nil}, {"明示取消し", context.Canceled}, {"SQL期限", context.DeadlineExceeded}, {"接続不良", driver.ErrBadConn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := setupR05DB(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				e := &sqlExecution{ctx: ctx}
				defer e.close()
				begins := 0
				c.observe = func(ctx context.Context, stage, _ string) error {
					if stage != "Begin" {
						return nil
					}
					begins++
					switch tc.cause {
					case context.Canceled:
						cancel()
						return waitForR03SQL(ctx)
					case context.DeadlineExceeded:
						return waitForR03SQL(ctx)
					case driver.ErrBadConn:
						return driver.ErrBadConn
					default:
						return errors.New("試験用の開始失敗")
					}
				}
				_, err := e.Exec("UPDATE t SET n=1")
				if err == nil || tc.cause != nil && !errors.Is(err, tc.cause) || e.failure != err || e.tx != nil {
					t.Fatal("開始時の失敗を保持していません")
				}
				inUse := db.Stats().InUse
				// JS所有者がSQL例外を捕捉した後、まだcloseを呼ばない状態で別の要求を実行する。
				next, stop := context.WithTimeout(context.Background(), time.Second)
				defer stop()
				file := filepath.Join(t.TempDir(), "next.sql")
				writeTestFile(t, file, "SELECT 1 AS id")
				body, nextErr := executeSQLAPIInExecution(next, "next", []string{file}, nil, nil)
				if inUse != 0 || nextErr != nil || body == nil || e.releaseConn != nil {
					t.Errorf("開始失敗後 InUse=%d 後続SELECT成功=%t 解放処理残留=%t", inUse, nextErr == nil && body != nil, e.releaseConn != nil)
				}
				if _, err2 := e.Exec("UPDATE t SET n=2"); err2 != err || !errors.Is(e.commit(), err) || begins != 1 {
					t.Fatal("開始失敗後の再実行または確定")
				}
				e.close()
				if db.Stats().InUse != 0 {
					t.Fatal("所有者終了後の接続が残っています")
				}
			})
		})
	}
}

func TestR03CheckGetterCancellation(t *testing.T) {
	for _, stage := range []string{"paramCheck", "outCheck"} {
		for _, fn := range []string{"nyanRunSQL", "nyanCallMe"} {
			for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
				t.Run(stage+"/"+fn+"/"+cause.Error(), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						c, _ := setupR05DB(t)
						file := filepath.Join(t.TempDir(), "op.sql")
						writeTestFile(t, file, "SELECT 1 AS id")
						snap := newAPIConfigSnapshot(map[string]APIConfig{"op": {SQL: []string{file}}}, "", [32]byte{})
						call := fmt.Sprintf("nyanRunSQL(%q)", file)
						if fn == "nyanCallMe" {
							call = "nyanCallMe({api:'op'})"
						}
						check := writeTestScript(t, "({get success(){"+call+";return true},status:200})")
						ctx, cancel := context.WithCancel(context.Background())
						defer cancel()
						c.observe = func(ctx context.Context, stage, _ string) error {
							if stage == "Query" {
								if cause == context.Canceled {
									cancel()
								}
								return waitForR03SQL(ctx)
							}
							return nil
						}
						var err error
						var body string
						var status int
						if stage == "paramCheck" {
							var allowed bool
							allowed, status, _, body, err = runCheckScriptInExecution(ctx, snap, check, nil, nil, nil)
							if allowed {
								t.Fatal("チェックが成功扱い")
							}
						} else {
							var handled bool
							handled, status, body, err = runOutCheckScriptInExecution(ctx, snap, APIConfig{OutCheck: check}, nil, 200, "application/json", []byte("{}"), nil)
							if !handled {
								t.Fatal("出力チェックの失敗が無視されました")
							}
						}
						if !reflect.DeepEqual(c.calls, []string{"Query"}) || err == nil || status != 500 || body != "" {
							t.Fatal("SQL到達回数またはチェック失敗の応答形式が不正")
						}
						if !errors.Is(err, cause) {
							t.Error("getterのSQL取消し原因を判定できません")
						}
					})
				})
			}
		}
	}
}

func TestR03CheckGetterBusinessError(t *testing.T) {
	old := dbType
	t.Cleanup(func() { dbType = old })
	for _, dbms := range []string{"sqlserver", "mysql", "postgres", "sqlite3", "duckdb"} {
		t.Run(dbms, func(t *testing.T) {
			dbType = dbms
			vm := goja.New()
			v, err := vm.RunString(`({get success(){throw new Error("context canceled")},status:200})`)
			if err != nil {
				t.Fatal(err)
			}
			body, err := checkResultToJSONString(v)
			if body != "" || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("業務例外とSQL取消しを区別できません")
			}
			var ex *goja.Exception
			if errors.As(err, &ex) != (dbms != "sqlserver") {
				t.Fatal("getter例外チェーンの扱いが不正")
			}
		})
	}
}

// 記録するのは接続番号・操作だけ。
type r03WireEvent struct {
	conn int
	op   string
}

func sqlServerTestTxReply(id int, data []byte) (string, []byte, error) {
	var op string
	if len(data) < 4 {
		return "", nil, errors.New("Txヘッダーなし")
	}
	off := int(binary.LittleEndian.Uint32(data[:4]))
	if off < 4 || off > len(data)-2 {
		return "", nil, errors.New("Txヘッダー長が不正")
	}
	var change byte
	switch binary.LittleEndian.Uint16(data[off:]) {
	case 5:
		op, change = "Begin", 8
	case 7:
		op, change = "Commit", 9
	case 8:
		op, change = "Rollback", 10
	default:
		return "", nil, errors.New("対象外のTx操作")
	}
	// ENVCHANGEの新値・旧値。トランザクション中は非ゼロの8バイト識別子。
	env := []byte{0xe3, 11, 0, change}
	desc := []byte{8, byte(id), 0, 0, 0, 0, 0, 0, 0}
	if op == "Begin" {
		env = append(env, desc...)
		env = append(env, 0)
	} else {
		env = append(env, 0)
		env = append(env, desc...)
	}
	return op, env, nil
}

func r03ServeTransactionPeer(conn net.Conn, id int, events chan<- r03WireEvent, allowRollback <-chan struct{}) error {
	active := false
	for {
		kind, data, err := readSQLServerTestPacket(conn)
		if err != nil {
			return err
		}
		var env []byte
		op := "SQL"
		switch kind {
		case 1: // SQL batch（Pingを含む）
		case 14: // Transaction Manager
			op, env, err = sqlServerTestTxReply(id, data)
			if err != nil {
				return err
			}
			active = op == "Begin"
		default:
			return errors.New("対象外のTDS要求")
		}
		events <- r03WireEvent{id, op}
		if op == "Rollback" {
			<-allowRollback
		}
		done := make([]byte, 13)
		done[0] = 0xfd
		if active {
			done[1] = 4
		}
		if err := writeSQLServerTestPacket(conn, 4, append(env, done...)); err != nil {
			return err
		}
	}
}

func TestR03PhysicalTransactionReuse(t *testing.T) {
	cert, ca := sqlServerTestCertificates(t, false)
	for _, route := range []string{"複数SQL", "共有JS"} {
		for _, end := range []string{"Commit", "Rollback", "明示取消し", "期限超過"} {
			t.Run(route+"/"+end, func(t *testing.T) {
				l, cfg := startSQLServerTestListener(t)
				cfg.DBCAFile = ca
				cfg.MaxOpenConnections, cfg.MaxIdleConnections = 1, 1
				events := make(chan r03WireEvent, 32)
				uncertain := end == "明示取消し" || end == "期限超過"
				allowRollback := make(chan struct{})
				release := sync.OnceFunc(func() { close(allowRollback) })
				if !uncertain {
					release()
				}
				firstClosed := make(chan struct{})
				var workers sync.WaitGroup
				accepted := make(chan struct{})
				go func() {
					defer close(accepted)
					for id := 1; ; id++ {
						raw, err := l.Accept()
						if err != nil {
							return
						}
						workers.Add(1)
						go func(id int, raw net.Conn) {
							defer workers.Done()
							if id == 1 {
								defer close(firstClosed)
							}
							_ = serveSQLServerTestSession(raw, cert, "", nil, func(conn net.Conn) error {
								return r03ServeTransactionPeer(conn, id, events, allowRollback)
							})
						}(id, raw)
					}
				}()
				defer func() { l.Close(); <-accepted; workers.Wait() }()
				defer release()
				pool, err := openSQLServer(cfg, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				oldDB, oldType := db, dbType
				db, dbType = pool, "sqlserver"
				defer func() { db, dbType = oldDB, oldType; pool.Close() }()
				watch, stop := context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				expect := func(id int, op string) {
					t.Helper()
					select {
					case got := <-events:
						if got != (r03WireEvent{id, op}) {
							t.Fatalf("通信順序の不一致 接続%d %s", got.conn, got.op)
						}
					case <-watch.Done():
						t.Fatalf("%sの通信を確認できません", op)
					}
				}
				expect(1, "SQL") // コネクタ自身のPing
				parent, cancel := context.WithCancel(watch)
				defer cancel()
				direct := newDirectSQLExecer(parent)
				defer direct.close()
				shared := &sqlExecution{ctx: parent}
				defer shared.close()
				finish := parent
				if end == "期限超過" {
					// 実通信には仮想時計が使えない。親は生かしたままSQL専用期限だけを短縮する。
					life := &direct.sqlLifetime
					if route == "共有JS" {
						life = &shared.sqlLifetime
					}
					life.sqlCtx, life.cancel = context.WithTimeout(parent, 350*time.Millisecond)
					finish = life.sqlCtx
				}
				var commit func() error
				var rollback func()
				var execer nyanSQLExecer
				if route == "共有JS" {
					execer = shared
					commit = shared.commit
					rollback = shared.close
				} else {
					tx, err := direct.begin()
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					execer = direct
					commit = func() error { return direct.commit(tx) }
					rollback = func() { _ = tx.Rollback() }
				}
				if _, err := execer.Exec("SELECT 1"); err != nil {
					t.Fatal(err)
				}
				expect(1, "Begin")
				expect(1, "SQL")
				switch end {
				case "Commit":
					if err := commit(); err != nil {
						t.Fatal(err)
					}
					expect(1, "Commit")
				case "Rollback":
					rollback()
					expect(1, "Rollback")
				default:
					if end == "明示取消し" {
						cancel()
					}
					<-finish.Done()
					if end == "期限超過" && (parent.Err() != nil || finish.Err() != context.DeadlineExceeded) {
						t.Fatal("親が生存中にSQL期限が切れることを確認できません")
					}
					expect(1, "Rollback")
				}
				next, err := pool.Conn(watch)
				if err != nil {
					t.Fatal("後続の接続を取得できません")
				}
				defer next.Close()
				// 上限1で、新規接続だけがConn取得完了までにPingを送る。
				// 不明な接続には後続SQLを送らず、サーバー側の接続番号で判定する。
				id := 1
				select {
				case ping := <-events:
					if ping != (r03WireEvent{2, "SQL"}) {
						t.Fatalf("予期しない接続%dの%s", ping.conn, ping.op)
					}
					id = 2
				default:
				}
				if uncertain != (id == 2) {
					t.Fatalf("後続要求の物理接続=%d（後続SQL未送信）", id)
				}
				if _, err := next.ExecContext(watch, "SELECT 1"); err != nil {
					t.Fatal("後続SQLが失敗")
				}
				expect(id, "SQL")
				if uncertain {
					// 応答保留中の後続SQL成功を確認してから保留を解除する。
					release()
					select {
					case <-firstClosed:
					case <-watch.Done():
						t.Fatal("旧接続の切断を確認できません")
					}
					rows, err := next.QueryContext(watch, "SELECT 1")
					if err != nil {
						t.Fatal("保留解除後の後続SQLが失敗")
					}
					if err := rows.Close(); err != nil {
						t.Fatal("後続SQLの結果解放に失敗")
					}
					expect(2, "SQL")
				}
			})
		}
	}
}

// 最初の2行でTDSパケットを満たし、同じSELECTがロック待ちに入る前の行を観測できるようにする。
// 第3行は専用の主キーを読み取れて初めて返る。通常時は件数0なので3になる。
const r03LiveSelectPrefix = `SELECT n AS marker, CAST(@@SPID AS int) AS session_id,
    REPLICATE(CAST('x' AS varchar(max)), 32768) AS padding
FROM (VALUES (1),(2)) AS prefix(n)
UNION ALL
SELECT 3 + COUNT(*), CAST(@@SPID AS int), CAST('' AS varchar(max))
FROM `
const r03LiveSelect = r03LiveSelectPrefix + `dbo.nyanql_probe WITH (READCOMMITTEDLOCK)
WHERE run_id = CAST(/*run_id*/'0' AS char(32))
OPTION (MAXDOP 1)`

// @@SPIDを同じSELECTに置くと、ロック前でもXACT_STATE()が1になる環境がある。
const r03LiveHealth = `SELECT 1 AS test_value, @@TRANCOUNT AS transaction_count, XACT_STATE() AS transaction_state`
const r03LiveSessionSQL = `SELECT CAST(@@SPID AS int)`

var r03LiveCases = [...]struct{ route, mode string }{
	{"複数SQL", "明示取消し"}, {"共有JS", "明示取消し"}, {"単一SQL", "親期限"}, {"単一SQL", "製品期限"},
}

type r03LiveFiles struct{ target, health, nowait, script string }

func r03LiveSQLFiles(t *testing.T) r03LiveFiles {
	t.Helper()
	dir := t.TempDir()
	f := r03LiveFiles{filepath.Join(dir, "target.sql"), filepath.Join(dir, "health.sql"),
		filepath.Join(dir, "nowait.sql"), filepath.Join(dir, "shared.js")}
	writeTestFile(t, f.target, r03LiveSelect)
	writeTestFile(t, f.health, r03LiveHealth)
	writeTestFile(t, f.nowait, strings.Replace(r03LiveSelect, "(READCOMMITTEDLOCK)", "(READCOMMITTEDLOCK, NOWAIT)", 1))
	writeTestFile(t, f.script, fmt.Sprintf("nyanRunSQL(%q); nyanRunSQL(%q, nyanAllParams)", f.health, f.target))
	return f
}

func (f r03LiveFiles) run(ctx context.Context, route string, params map[string]any) ([]byte, error) {
	switch route {
	case "共有JS":
		s, err := runScriptInExecution(ctx, newAPIConfigSnapshot(nil, "", [32]byte{}), []string{f.script}, params, APIRuntimeConfig{}, false, nil)
		return []byte(s), err
	case "複数SQL":
		return executeSQLAPIInExecution(ctx, "timeout", []string{f.health, f.target}, params, nil)
	case "単一SQL":
		return executeSQLAPIInExecution(ctx, "timeout", []string{f.target}, params, nil)
	default:
		return nil, errors.New("試験経路が不正")
	}
}

// 接続、Tx、SQL送信、取消し、行・列情報は製品と固定ドライバに委譲する。
// 指定の要求・準備済みSELECTに限り、実際に読めた先頭行を試験へ通知する。
type r03LiveConnector struct{ *sqlServerConnector }
type r03LiveConn struct {
	*sqlServerConn
	session int64
}
type r03LiveSessionKey struct{}
type r03LiveStmt struct {
	*mssql.Stmt
	watch *r03LiveWatch
}
type r03LiveRows struct {
	*mssql.Rows
	first func([]driver.Value)
}
type r03LiveWatchKey struct{}
type r03LiveWatch struct {
	query string
	first func(context.Context, []driver.Value)
}

func (c r03LiveConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	conn, err := c.sqlServerConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	physical := conn.(*sqlServerConn)
	session, err := r03LiveSessionID(ctx, physical)
	if err != nil {
		physical.Close()
		return nil, errors.New("新規物理接続のセッションIDを取得できません")
	}
	return r03LiveConn{physical, session}, nil
}

// ログインした物理接続ごとに一度だけ実行する。再貸出し時には照合用のSQLを挟まない。
func r03LiveSessionID(ctx context.Context, conn *sqlServerConn) (int64, error) {
	stmt, err := conn.PrepareContext(ctx, r03LiveSessionSQL)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	rows, err := stmt.(driver.StmtQueryContext).QueryContext(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	values := make([]driver.Value, len(rows.Columns()))
	if len(values) != 1 || rows.Next(values) != nil {
		return 0, errors.New("セッションIDの結果行が不正")
	}
	id, ok := values[0].(int64)
	if !ok || id <= 0 {
		return 0, errors.New("セッションIDが不正")
	}
	if rows.Next(values) != io.EOF {
		return 0, errors.New("セッションIDの結果終了を確認できません")
	}
	return id, nil
}

func (c r03LiveConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.sqlServerConn.PrepareContext(ctx, query)
	if trace, ok := ctx.Value(r07TraceKey{}).(*r07Trace); ok && err == nil {
		return r07InsertStmt{stmt.(*mssql.Stmt), c.session, trace}, nil
	}
	if id, ok := ctx.Value(r03LiveSessionKey{}).(*int64); ok && err == nil {
		*id = c.session
	}
	watch, _ := ctx.Value(r03LiveWatchKey{}).(*r03LiveWatch)
	if err != nil || watch == nil || query != watch.query {
		return stmt, err
	}
	return r03LiveStmt{stmt.(*mssql.Stmt), watch}, nil
}

func (s r03LiveStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.Stmt.QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	return &r03LiveRows{rows.(*mssql.Rows), func(values []driver.Value) { s.watch.first(ctx, values) }}, nil
}

func (r *r03LiveRows) Next(values []driver.Value) error {
	err := r.Rows.Next(values)
	if err == nil && r.first != nil {
		r.first(values)
		r.first = nil
	}
	return err
}

func r03LiveInUse(t *testing.T, pool *sql.DB, want int) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for pool.Stats().InUse != want && time.Now().Before(until) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := pool.Stats().InUse; n != want {
		t.Errorf("接続解放の期限超過 InUse=%d 期待=%d", n, want)
	} else {
		t.Logf("InUse=%d", want)
	}
}

func r03LiveNumber(err error) int32 {
	var safe *sqlServerExecutionError
	if errors.As(err, &safe) {
		return safe.number
	}
	var server mssql.Error
	if errors.As(err, &server) {
		return server.Number
	}
	return 0
}

func r03LiveResult(body []byte, rows any) bool {
	var envelope SQLResponse
	return json.Unmarshal(body, &envelope) == nil && envelope.Success && envelope.Status == 200 &&
		json.Unmarshal(envelope.Result, rows) == nil
}

func r03LiveHealthResult(body []byte, err error, session int64, controlID int) (string, bool) {
	if err != nil {
		return fmt.Sprintf("SQL実行失敗 SQL Server番号=%d", r03LiveNumber(err)), false
	}
	var rows []map[string]json.RawMessage
	if !r03LiveResult(body, &rows) {
		return "成功応答・結果配列を取得できません", false
	}
	if len(rows) != 1 {
		return fmt.Sprintf("結果行数=%d（期待1）", len(rows)), false
	}
	// ログに出すのは照合用の整数か診断区分だけ。欠落・NULLを0として扱わない。
	field := func(name string) string {
		raw, ok := rows[0][name]
		if !ok {
			return "列なし"
		}
		if string(raw) == "null" {
			return "NULL"
		}
		if _, err := strconv.ParseInt(string(raw), 10, 32); err != nil {
			return "整数以外"
		}
		return string(raw)
	}
	value := field("test_value")
	depth, state := field("transaction_count"), field("transaction_state")
	return fmt.Sprintf("セッション=%d 値=%s @@TRANCOUNT=%s XACT_STATE()=%s", session, value, depth, state),
		session > 0 && session != int64(controlID) && value == "1" && depth == "0" && state == "0"
}

func r03LiveReadHealth(ctx context.Context, f r03LiveFiles, controlID int) (string, bool) {
	var session int64
	ctx = context.WithValue(ctx, r03LiveSessionKey{}, &session)
	body, err := executeSQLAPIInExecution(ctx, "recovery", []string{f.health}, nil, nil)
	return r03LiveHealthResult(body, err, session, controlID)
}

func r03LiveRecovery(t *testing.T, f r03LiveFiles, controlID int, phase string) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	observation, ok := r03LiveReadHealth(ctx, f, controlID)
	r03LiveInUse(t, db, 1)
	if !ok {
		t.Fatalf("%s 独立要求の照合失敗 %s", phase, observation)
	}
	t.Logf("%s 独立要求 %s", phase, observation)
}

func TestR03LiveRecoveryResult(t *testing.T) {
	f := r03LiveSQLFiles(t)
	probe := &r06Connector{}
	pool := sql.OpenDB(probe)
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { pool.Close(); db, dbType = oldDB, oldType })
	for _, tc := range []struct {
		name, column, dbType string
		index                int
		value                driver.Value
		session              int64
		want                 string
		ok                   bool
	}{
		{"正常", "test_value", "INT", 0, int64(1), 56, "セッション=56 値=1 @@TRANCOUNT=0 XACT_STATE()=0", true},
		{"制御と同じ接続", "test_value", "INT", 0, int64(1), 55, "セッション=55", false},
		{"接続未観測", "test_value", "INT", 0, int64(1), 0, "セッション=0", false},
		{"対照値不一致", "test_value", "INT", 0, int64(0), 56, "値=0", false},
		{"未完了Tx", "transaction_count", "INT", 1, int64(1), 56, "@@TRANCOUNT=1", false},
		{"状態1", "transaction_state", "SMALLINT", 2, int64(1), 56, "@@TRANCOUNT=0 XACT_STATE()=1", false},
		{"Tx異常", "transaction_state", "SMALLINT", 2, int64(-1), 56, "XACT_STATE()=-1", false},
		{"列なし", "other", "INT", 1, int64(0), 56, "@@TRANCOUNT=列なし", false},
		{"NULL", "transaction_state", "SMALLINT", 2, nil, 56, "XACT_STATE()=NULL", false},
		{"文字列", "transaction_count", "NVARCHAR", 1, "非公開の値", 56, "@@TRANCOUNT=整数以外", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe.columns = []string{"test_value", "transaction_count", "transaction_state"}
			probe.meta = []r06Meta{{name: "INT"}, {name: "INT"}, {name: "SMALLINT"}}
			probe.row = []driver.Value{int64(1), int64(0), int64(0)}
			probe.columns[tc.index], probe.meta[tc.index].name, probe.row[tc.index] = tc.column, tc.dbType, tc.value
			calls := probe.calls
			body, err := executeSQLAPIInExecution(t.Context(), "recovery", []string{f.health}, nil, nil)
			observation, ok := r03LiveHealthResult(body, err, tc.session, 55)
			if ok != tc.ok || !strings.Contains(observation, tc.want) || strings.Contains(observation, "非公開の値") {
				t.Fatalf("独立要求の照合結果が不正: %s", observation)
			}
			if probe.calls != calls+1 || probe.query != r03LiveHealth || strings.Contains(strings.ToUpper(probe.query), "@@SPID") || len(probe.args) != 0 {
				t.Fatal("独立要求のSQL実行が不正")
			}
		})
	}
}

func r03LiveCase(t *testing.T, overall context.Context, f r03LiveFiles, params map[string]any, query, route, mode string, controlID int) {
	t.Helper()
	budget := 12 * time.Second
	want := context.Canceled
	switch mode {
	case "親期限":
		budget, want = 4*time.Second, context.DeadlineExceeded
	case "製品期限":
		budget, want = 65*time.Second, context.DeadlineExceeded
	}
	parent, stop := context.WithTimeout(overall, budget)
	defer stop()
	var sqlCtx context.Context
	var firstAt time.Time
	var session int64
	var trigger *time.Timer
	noticed := make(chan time.Time, 1)
	watch := &r03LiveWatch{query: query, first: func(ctx context.Context, values []driver.Value) {
		if len(values) != 3 || (values[0] != int64(1) && values[0] != int64(2)) {
			return
		}
		session, _ = values[1].(int64)
		sqlCtx, firstAt = ctx, time.Now()
		context.AfterFunc(ctx, func() { noticed <- time.Now() })
		if mode == "明示取消し" {
			trigger = time.AfterFunc(250*time.Millisecond, stop)
		}
	}}
	start := time.Now()
	body, err := f.run(context.WithValue(parent, r03LiveWatchKey{}, watch), route, params)
	end := time.Now()
	if trigger != nil {
		trigger.Stop()
	}
	if sqlCtx == nil || session <= 0 || int(session) == controlID {
		t.Fatalf("対象SELECTの先頭行を確認できず判定不能 SQL Server番号=%d", r03LiveNumber(err))
	}
	if len(body) != 0 || !errors.Is(err, want) || sqlCtx.Err() != want || r03LiveNumber(err) != 0 {
		t.Fatalf("取消し原因または部分結果の判定失敗 期待=%v SQL Server番号=%d 本文あり=%t", want, r03LiveNumber(err), len(body) != 0)
	}
	deadline, ok := sqlCtx.Deadline()
	parentEnd, _ := parent.Deadline()
	switch mode {
	case "親期限":
		if !ok || !deadline.Equal(parentEnd) || parent.Err() != want || !firstAt.Before(deadline) {
			t.Fatal("親期限を識別できません")
		}
	case "製品期限":
		// 起算は呼出し開始と先頭行取得の間。実際の30秒を一度だけ待つ。
		if sqlServerExecutionTimeout != 30*time.Second || !ok || parent.Err() != nil || !firstAt.Before(deadline) || !deadline.Before(parentEnd) || end.Before(deadline) ||
			deadline.Before(start.Add(30*time.Second)) || deadline.After(firstAt.Add(30*time.Second)) {
			t.Fatal("製品の30秒期限を識別できません")
		}
	default:
		if parent.Err() != context.Canceled || trigger == nil {
			t.Fatal("明示取消しを識別できません")
		}
	}
	select {
	case at := <-noticed:
		t.Logf("%s/%s セッション=%d 開始から先頭行=%v SQL期限設定=%v context終了観測=%v 製品処理終了=%v 原因=%v",
			route, mode, session, firstAt.Sub(start), deadline.Sub(start), at.Sub(start), end.Sub(start), want)
	case <-time.After(time.Second):
		t.Fatal("context終了通知を観測できません")
	}
}

// DMLに入る前に専有セッションの状態を判定し、INSERT直後の件数を結果行で取得する。
func r03LiveInsertControlRow(ctx context.Context, conn *sql.Conn, id string) error {
	const batch = `DECLARE @depth int = @@TRANCOUNT, @state int = XACT_STATE(), @written int = 0;
IF @depth = 1 AND @state = 1
BEGIN
    INSERT INTO dbo.nyanql_probe WITH (ROWLOCK, XLOCK)
        (run_id, min_id, max_id, amount, occurred_at, guid_value, payload)
    VALUES (@p1, 0, 1, 0, CAST('2026-01-01T00:00:00+00:00' AS datetimeoffset(7)),
        CAST('00000000-0000-0000-0000-000000000001' AS uniqueidentifier), 0x000001);
    SET @written = @@ROWCOUNT;
END;
SELECT @depth, @state, @written;`
	var depth, state, written int
	if err := conn.QueryRowContext(ctx, batch, id).Scan(&depth, &state, &written); err != nil {
		return fmt.Errorf("制御行の作成・結果取得に失敗 SQL Server番号=%d", r03LiveNumber(err))
	}
	if depth != 1 || state != 1 || written != 1 {
		return fmt.Errorf("制御行の条件不一致 INSERT前@@TRANCOUNT=%d XACT_STATE()=%d INSERT件数=%d", depth, state, written)
	}
	return nil
}

func TestR03LiveControlInsertResult(t *testing.T) {
	probe := &r06Connector{columns: []string{"depth", "state", "written"}}
	pool := sql.OpenDB(probe)
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const id = "87d2c0483c9e4dbfa44455e5da337622"
	for _, tc := range []struct {
		name   string
		row    []driver.Value
		wantOK bool
	}{
		{"未確定の1件", []driver.Value{int64(1), int64(1), int64(1)}, true},
		{"Txなし", []driver.Value{int64(0), int64(0), int64(0)}, false},
		{"Tx異常", []driver.Value{int64(1), int64(-1), int64(0)}, false},
		{"書込み0件", []driver.Value{int64(1), int64(1), int64(0)}, false},
		{"結果行なし", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe.row = tc.row
			err := r03LiveInsertControlRow(ctx, conn, id)
			if (err == nil) != tc.wantOK || len(probe.args) != 1 || probe.args[0].Value != id || strings.Contains(probe.query, id) {
				t.Fatal("制御行の結果判定またはバインドが不正")
			}
		})
	}
}

func TestR03LiveTimeout(t *testing.T) {
	path, explicit := os.LookupEnv("NYANQL_SQLSERVER_TIMEOUT_CONFIG")
	if !explicit {
		t.Skip("専用SQL Serverのロック待ち試験は端末から明示的に実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	p, err := sqlServerParams(cfg)
	if err != nil {
		t.Fatal("専用DBの接続設定が不正")
	}
	pool := sql.OpenDB(r03LiveConnector{&sqlServerConnector{p, sqlServerConnectionTimeout}})
	configureDBPool(pool, cfg)
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	defer func() { pool.Close(); db, dbType = oldDB, oldType }()
	resetJavascriptInclude(t)
	f := r03LiveSQLFiles(t)
	var nonce [16]byte
	rand.Read(nonce[:])
	id := hex.EncodeToString(nonce[:])
	params := map[string]any{"run_id": id}
	query, args, rows, err := prepareSQLExecution(r03LiveSelect, params)
	if err != nil || !rows || !reflect.DeepEqual(args, []any{id}) {
		t.Fatal("対象SELECTの分類・別引数への展開に失敗")
	}
	overall, stop := context.WithTimeout(context.Background(), 115*time.Second)
	defer stop()
	control, err := pool.Conn(overall)
	if err != nil {
		t.Fatalf("制御接続の取得に失敗 %v", safeSQLServerError(err))
	}
	defer func() { control.Close(); r03LiveInUse(t, pool, 0) }()
	var controlID, compatibility int
	var version, edition string
	const identity = `SELECT @@SPID, CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)),
CAST(SERVERPROPERTY('Edition') AS nvarchar(128)), compatibility_level FROM sys.databases
WHERE name=DB_NAME() AND name=@p1 AND ORIGINAL_LOGIN()=@p2`
	if control.QueryRowContext(overall, identity, cfg.DBName, cfg.DBUsername).Scan(&controlID, &version, &edition, &compatibility) != nil || controlID <= 0 {
		t.Fatal("専用DB・ログインの照合に失敗")
	}
	t.Logf("制御セッション=%d SQL Server %s %s 互換性=%d", controlID, version, edition, compatibility)

	body, err := f.run(overall, "単一SQL", params)
	var prefix []struct {
		Marker  int
		Session int `json:"session_id"`
		Padding string
	}
	if err != nil || !r03LiveResult(body, &prefix) || len(prefix) != 3 {
		t.Fatalf("ロックなしの対象SELECTに失敗 番号=%d", r03LiveNumber(err))
	}
	seen := make(map[int]bool)
	for _, row := range prefix {
		if row.Session <= 0 || row.Session == controlID || row.Session != prefix[0].Session || seen[row.Marker] ||
			row.Marker < 1 || row.Marker > 3 || (row.Marker == 3 && row.Padding != "") ||
			(row.Marker < 3 && row.Padding != strings.Repeat("x", 32768)) {
			t.Fatal("ロックなし対照の結果が不一致")
		}
		seen[row.Marker] = true
	}
	t.Logf("対照 セッション=%d 先頭2行・対象件数0を確認", prefix[0].Session)
	r03LiveInUse(t, pool, 1)
	r03LiveRecovery(t, f, controlID, "ロック前対照")

	// BEGINの応答を失った場合も、同じ専有接続で独立した期限付きROLLBACKを試みる。
	defer func() {
		clean, end := context.WithTimeout(context.Background(), 10*time.Second)
		defer end()
		var depth, state int
		_, rb := control.ExecContext(clean, "IF @@TRANCOUNT > 0 ROLLBACK TRANSACTION")
		if rb != nil || control.QueryRowContext(clean, "SELECT @@TRANCOUNT, XACT_STATE()").Scan(&depth, &state) != nil || depth != 0 || state != 0 {
			t.Error("制御トランザクションのROLLBACKを確認できません")
			_ = control.Raw(func(any) error { return driver.ErrBadConn })
		} else {
			t.Logf("制御セッション=%d ROLLBACK後 @@TRANCOUNT=0 XACT_STATE()=0", controlID)
		}
		verify, finish := context.WithTimeout(context.Background(), 10*time.Second)
		defer finish()
		var other, count int
		if pool.QueryRowContext(verify, "SELECT @@SPID, COUNT(*) FROM dbo.nyanql_probe WHERE run_id=CAST(@p1 AS char(32))", id).Scan(&other, &count) != nil ||
			other <= 0 || other == controlID || count != 0 {
			t.Error("別接続で後始末後の残存0件を確認できません")
		} else {
			t.Logf("後始末確認 セッション=%d 残存=0", other)
		}
	}()
	if _, err = control.ExecContext(overall, "BEGIN TRANSACTION"); err != nil {
		t.Fatal("制御トランザクションの開始に失敗")
	}
	if err := r03LiveInsertControlRow(overall, control, id); err != nil {
		t.Fatal(err)
	}
	t.Log("制御セッションでINSERT前@@TRANCOUNT=1 XACT_STATE()=1 INSERT件数=1")
	checkLock := func() {
		t.Helper()
		var depth, state, count int
		if err := control.QueryRowContext(overall, "SELECT @@TRANCOUNT, XACT_STATE(), (SELECT COUNT(*) FROM dbo.nyanql_probe WHERE run_id=CAST(@p1 AS char(32)))", id).Scan(&depth, &state, &count); err != nil {
			t.Fatalf("制御行の照合に失敗 SQL Server番号=%d", r03LiveNumber(err))
		}
		if depth != 1 || state != 1 || count != 1 {
			t.Fatalf("制御行の照合不一致 @@TRANCOUNT=%d XACT_STATE()=%d 未確定行=%d", depth, state, count)
		}
	}
	checkLock()
	comp, cancel := context.WithTimeout(overall, 6*time.Second)
	body, err = executeSQLAPIInExecution(comp, "nowait", []string{f.nowait}, params, nil)
	cancel()
	if len(body) != 0 || r03LiveNumber(err) != 1222 || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NOWAITの対照でロック競合を確認できません 番号=%d", r03LiveNumber(err))
	}
	t.Log("ロックあり対照 SQL Server番号1222")
	for _, tc := range r03LiveCases {
		if !t.Run(tc.route+tc.mode, func(t *testing.T) {
			// 途中の検証失敗でも独立要求と解放を記録する。制御Txの終了は全ケースの後。
			defer r03LiveRecovery(t, f, controlID, "取消し後")
			r03LiveCase(t, overall, f, params, query, tc.route, tc.mode, controlID)
		}) {
			return
		}
		checkLock()
	}
}

// 実DB用と同じSQL・JS・取消し判定を仮想時計で通す。行の通知と待機だけを計測用ドライバで代用する。
func TestR03LiveTimeoutPlan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := setupR05DB(t)
		f := r03LiveSQLFiles(t)
		params := map[string]any{"run_id": "00000000000000000000000000000001"}
		q, args, rows, err := prepareSQLExecution(r03LiveSelect, params)
		if err != nil || !rows || !reflect.DeepEqual(args, []any{params["run_id"]}) || !strings.Contains(q, "CAST(@p1 AS char(32))") {
			t.Fatal("実DB試験SQLの分類・バインド失敗")
		}
		c.observe = func(ctx context.Context, stage, src string) error {
			if stage != "Query" {
				return nil
			}
			if strings.Contains(src, "(READCOMMITTEDLOCK, NOWAIT)") {
				return mssql.Error{Number: 1222}
			}
			if src == q {
				watch, ok := ctx.Value(r03LiveWatchKey{}).(*r03LiveWatch)
				if !ok || watch.query != src {
					return errors.New("対象SQLの観測条件が不正")
				}
				watch.first(ctx, []driver.Value{int64(1), int64(52), "x"})
				return waitForR03SQL(ctx)
			}
			if src != r03LiveHealth {
				return errors.New("未定義の試験SQL")
			}
			return nil
		}
		body, err := executeSQLAPIInExecution(context.Background(), "nowait", []string{f.nowait}, params, nil)
		if len(body) != 0 || r03LiveNumber(err) != 1222 || errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("番号1222の対照が不正")
		}
		for _, tc := range r03LiveCases {
			r03LiveCase(t, context.Background(), f, params, q, tc.route, tc.mode, 51)
			synctest.Wait()
			r03LiveInUse(t, db, 0)
		}
	})
}

// 模擬ピアで使うSQLと列名はASCIIに限る。
func sqlServerTestWide(s string) []byte {
	var b []byte
	for _, ch := range s {
		b = binary.LittleEndian.AppendUint16(b, uint16(ch))
	}
	return b
}

func sqlServerTestIntRow(names []string, values ...uint32) []byte {
	reply := binary.LittleEndian.AppendUint16([]byte{0x81}, uint16(len(names)))
	for _, name := range names {
		reply = append(reply, 0, 0, 0, 0, 0, 0, 0x38, byte(len(name))) // INT4
		reply = append(reply, sqlServerTestWide(name)...)
	}
	reply = append(reply, 0xd1)
	for _, v := range values {
		reply = binary.LittleEndian.AppendUint32(reply, v)
	}
	return reply
}

// 模擬TDS応答で物理接続の識別、先頭行の観測、同じ接続の再貸出し後の状態照合を検査する。
func TestR03LiveTimeoutRowObservation(t *testing.T) {
	l, cfg := startSQLServerTestListener(t)
	cert, ca := sqlServerTestCertificates(t, false)
	cfg.DBCAFile = ca
	params, err := sqlServerParams(cfg)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		raw, err := l.Accept()
		if err == nil {
			err = serveSQLServerTestSession(raw, cert, "", nil, func(c net.Conn) error {
				done := make([]byte, 13)
				done[0] = 0xfd
				if kind, _, err := readSQLServerTestPacket(c); err != nil || kind != 1 {
					return errors.New("試験Pingがありません")
				}
				if err := writeSQLServerTestPacket(c, 4, done); err != nil {
					return err
				}
				batch := func(sql string) bool {
					kind, data, err := readSQLServerTestPacket(c)
					if err != nil || kind != 1 || len(data) < 4 {
						return false
					}
					start := int(binary.LittleEndian.Uint32(data))
					return start >= 4 && start <= len(data) && bytes.Equal(data[start:], sqlServerTestWide(sql))
				}
				oneRow := func(names []string, values ...uint32) error {
					reply := sqlServerTestIntRow(names, values...)
					return writeSQLServerTestPacket(c, 4, append(reply, done...))
				}
				if !batch(r03LiveSessionSQL) {
					return errors.New("ログイン後のSPID取得SQLが不正")
				}
				if err := oneRow([]string{"id"}, 78); err != nil {
					return err
				}
				if kind, _, err := readSQLServerTestPacket(c); err != nil || kind != 3 {
					return errors.New("引数付きQueryがありません")
				}
				// COLMETADATA（列n、INT4）と2件のROW。
				reply := []byte{0x81, 1, 0, 0, 0, 0, 0, 0, 0, 0x38, 1, 'n', 0,
					0xd1, 1, 0, 0, 0, 0xd1, 2, 0, 0, 0}
				if err := writeSQLServerTestPacket(c, 4, append(reply, done...)); err != nil {
					return err
				}
				if !batch(r03LiveHealth) {
					return errors.New("再貸出し後の最初のSQLが状態照合ではありません")
				}
				return oneRow([]string{"test_value", "transaction_count", "transaction_state"}, 1, 0, 0)
			})
		}
		finished <- err
	}()
	defer func() {
		l.Close()
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}()
	pool := sql.OpenDB(r03LiveConnector{&sqlServerConnector{params, 3 * time.Second}})
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	defer func() { pool.Close(); db, dbType = oldDB, oldType }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	calls := 0
	watch := &r03LiveWatch{query: "SELECT @p1 AS n", first: func(sqlCtx context.Context, v []driver.Value) {
		calls++
		if _, ok := sqlCtx.Deadline(); !ok || !reflect.DeepEqual(v, []driver.Value{int64(1)}) {
			t.Error("先頭行またはSQLの期限が不正")
		}
	}}
	file := filepath.Join(t.TempDir(), "one.sql")
	writeTestFile(t, file, "SELECT /*n*/1 AS n")
	body, err := executeSQLAPIInExecution(context.WithValue(ctx, r03LiveWatchKey{}, watch), "probe", []string{file}, map[string]any{"n": 1}, nil)
	var rows []map[string]int
	if err != nil || calls != 1 || !r03LiveResult(body, &rows) || !reflect.DeepEqual(rows, []map[string]int{{"n": 1}, {"n": 2}}) {
		t.Fatal("固定ドライバからの行通知または製品の結果変換に失敗")
	}
	observation, ok := r03LiveReadHealth(ctx, r03LiveSQLFiles(t), 77)
	if !ok || !strings.Contains(observation, "セッション=78 ") {
		t.Fatalf("同じ物理接続での状態照合に失敗 %s", observation)
	}
}

// R07の製品要求だけで、実際のExecの接続・別引数・結果番号を記録する。
// ドライバの結果とエラーは製品へそのまま返し、本文やSQLは記録しない。
type r07Row [2]int64 // キー、値
type r07TraceKey struct{}
type r07Insert struct {
	session                   int64
	row                       r07Row
	bound, failed, primaryKey bool
	number                    int32
}
type r07Trace []r07Insert

func (trace *r07Trace) record(session int64, args []driver.NamedValue, err error) {
	call := r07Insert{session: session, failed: err != nil, number: r03LiveNumber(err)}
	if len(args) == 2 {
		var keyOK, valueOK bool
		call.row[0], keyOK = args[0].Value.(int64)
		call.row[1], valueOK = args[1].Value.(int64)
		call.bound = keyOK && valueOK
	}
	call.primaryKey = call.number == 2627
	var server mssql.Error
	if call.number == 3621 && errors.As(err, &server) {
		for _, detail := range server.All {
			if detail.Number == 2627 {
				call.primaryKey = true
			}
		}
	}
	*trace = append(*trace, call)
}

type r07InsertStmt struct {
	*mssql.Stmt
	session int64
	trace   *r07Trace
}

func (s r07InsertStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	result, err := s.Stmt.ExecContext(ctx, args)
	s.trace.record(s.session, args, err)
	return result, err
}

// 製品要求とは別の観測用接続から読む。キー順の表全体で余分な行や既存値の変化も検出する。
func r07CheckRows(t *testing.T, parent context.Context, observer *sql.Conn, table, phase string, want []r07Row) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	rows, err := observer.QueryContext(ctx, "SELECT item_key,item_value FROM "+table+" ORDER BY item_key")
	if err != nil {
		t.Fatalf("%s 観測接続のSELECT 期待=%v 実測=取得失敗 番号=%d 期限超過=%t", phase, want, r03LiveNumber(err), ctx.Err() != nil)
	}
	defer rows.Close()
	var got []r07Row
	for rows.Next() {
		var row r07Row
		if err := rows.Scan(&row[0], &row[1]); err != nil {
			t.Fatalf("%s 観測接続のScan 期待=%v 読取済み=%v 番号=%d", phase, want, got, r03LiveNumber(err))
		}
		got = append(got, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatalf("%s 観測接続の読取終了 期待=%v 読取済み=%v 番号=%d 期限超過=%t", phase, want, got, r03LiveNumber(err), ctx.Err() != nil)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s 観測接続の確定行（キー・値）期待=%v 実測=%v", phase, want, got)
	}
	t.Logf("%s 観測接続の確定行（キー・値）=%v", phase, got)
}

type r07Case struct {
	name          string
	js, caught    bool
	first, second r07Row
}

// 未捕捉のJS例外ではGoの型付きエラーが文字列になる。公開形式の番号だけを読む。
func r07ProductNumber(err error) int32 {
	if n := r03LiveNumber(err); n != 0 || err == nil {
		return n
	}
	_, tail, ok := strings.Cut(err.Error(), "SQL ServerのSQL実行に失敗しました（エラー番号")
	if !ok {
		return 0
	}
	digits, _, closed := strings.Cut(tail, "）")
	n, parseErr := strconv.ParseInt(digits, 10, 32)
	if !closed || parseErr != nil {
		return 0
	}
	return int32(n)
}

func r07CheckRequest(t *testing.T, parent context.Context, tc r07Case, files []string, script string, observer int64) {
	t.Helper()
	var trace r07Trace
	ctx, cancel := context.WithTimeout(context.WithValue(parent, r07TraceKey{}, &trace), 10*time.Second)
	defer cancel()
	params := map[string]any{"k1": tc.first[0], "v1": tc.first[1], "k2": tc.second[0], "v2": tc.second[1]}
	var body []byte
	var err error
	if tc.js {
		var result string
		result, err = runScriptInExecution(ctx, newAPIConfigSnapshot(nil, "", [32]byte{}), []string{script}, params, APIRuntimeConfig{}, false, nil)
		body = []byte(result)
	} else {
		body, err = executeSQLAPIInExecution(ctx, "r07", files, params, nil)
	}
	duplicate := tc.first[0] == tc.second[0]
	if len(trace) != 2 {
		t.Errorf("製品INSERTの呼出し数 期待=2 実測=%d", len(trace))
	}
	for i, call := range trace {
		want := tc.first
		if i == 1 {
			want = tc.second
		}
		wantFailure := duplicate && i == 1
		t.Logf("INSERT%d 接続=%d 別引数=%t キー・値=%v 失敗=%t 代表番号=%d 主キー違反2627=%t", i+1, call.session, call.bound, call.row, call.failed, call.number, call.primaryKey)
		if i > 1 || !call.bound || call.row != want || call.session <= 0 || call.session == observer || call.session != trace[0].session ||
			call.failed != wantFailure || call.primaryKey != wantFailure {
			t.Errorf("INSERT%d 期待=別接続Bで別引数%v 失敗=%t 主キー違反=%t 実測は上記（A=%d）", i+1, want, wantFailure, wantFailure, observer)
		}
	}

	caught, _ := params["caught"].(bool)
	var response SQLResponse
	validResponse := json.Unmarshal(body, &response) == nil && response.Success && response.Status == 200 && string(response.Result) == "{}"
	number := r07ProductNumber(err)
	t.Logf("製品要求 失敗=%t 応答バイト数=%d 成功応答=%t 代表番号=%d JS捕捉=%t", err != nil, len(body), validResponse, number, caught)
	if caught != tc.caught || ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Errorf("製品要求 期待=期限内・JS捕捉%t 実測=要求context %v・JS捕捉%t", tc.caught, ctx.Err(), caught)
	}
	if duplicate {
		if err == nil || len(body) != 0 || len(trace) != 2 || number == 0 || number != trace[1].number {
			t.Error("製品要求は2件目の主キー違反と同じ代表番号で失敗し、空の本文を返す必要があります")
		}
	} else if err != nil || !validResponse {
		t.Errorf("製品要求 期待=成功・状態200・結果{} 実測=状態%d・エラー種別%T", response.Status, err)
	}
}

// 実DB・オフライン共通の5ケース。表名のみ内部生成し、全データ値は2Way SQLの別引数とする。
func r07Transactions(t *testing.T, pool *sql.DB, live bool) {
	t.Helper()
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	defer func() { db, dbType = oldDB, oldType }()
	resetJavascriptInclude(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	a, err := pool.Conn(ctx)
	if err != nil {
		t.Fatalf("Aの接続取得 期待=成功 実測=%v 番号=%d 一時表作成前", safeSQLServerError(err), r03LiveNumber(err))
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Errorf("Aの返却失敗 番号=%d", r03LiveNumber(err))
		}
		r03LiveInUse(t, pool, 0)
	}()
	var observer int64 = 1 // オフラインでは2接続を試験用の番号で区別する。
	existence := "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=@p1"
	if live {
		var version, edition string
		var level int
		if _, err := a.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			t.Fatalf("Aの自動コミット・READ COMMITTED設定失敗 番号=%d 一時表作成前", r03LiveNumber(err))
		}
		const identity = `SELECT @@SPID, CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)), compatibility_level
FROM sys.databases WHERE name=DB_NAME() AND name=@p1 AND ORIGINAL_LOGIN()=@p2`
		err := a.QueryRowContext(ctx, identity, "nyanql_sqlserver_test", "nyanql_probe_login").Scan(&observer, &version, &edition, &level)
		if err != nil || observer <= 0 {
			t.Fatalf("Aの専用DB・ログイン照合 期待=正のSPID 実測=%d 番号=%d 一時表作成前", observer, r03LiveNumber(err))
		}
		t.Logf("AのSPID=%d SQL Server %s %s 互換性=%d", observer, version, edition, level)
		var depth, state int
		if err := a.QueryRowContext(ctx, "SELECT @@TRANCOUNT, XACT_STATE()").Scan(&depth, &state); err != nil || depth != 0 || state != 0 {
			t.Fatalf("Aの初期状態 期待=0,0 実測=%d,%d 読取成功=%t 番号=%d 一時表作成前", depth, state, err == nil, r03LiveNumber(err))
		}
		existence = "SELECT CASE WHEN OBJECT_ID(N'tempdb..'+@p1,N'U') IS NULL THEN 0 ELSE 1 END"
	}

	var nonce [16]byte
	rand.Read(nonce[:])
	name := "##nyanql_r07_" + hex.EncodeToString(nonce[:])
	table := "[" + name + "]"
	t.Logf("今回の一時表名=%s", name)
	if _, err := a.ExecContext(ctx, "CREATE TABLE "+table+" (item_key INT NOT NULL PRIMARY KEY, item_value INT NOT NULL)"); err != nil {
		t.Fatalf("一時表CREATE 期待=成功 実測=失敗 番号=%d 作成成功を確認できずDROP対象外", r03LiveNumber(err))
	}
	defer func() {
		clean, end := context.WithTimeout(context.Background(), 8*time.Second)
		defer end()
		if _, err := a.ExecContext(clean, "DROP TABLE "+table); err != nil {
			t.Errorf("後始末DROP 期待=成功 実測=失敗 番号=%d", r03LiveNumber(err))
			return
		}
		var count int
		if err := a.QueryRowContext(clean, existence, name).Scan(&count); err != nil || count != 0 {
			t.Errorf("DROP後の表の存在 期待=0 実測=%d 読取成功=%t 番号=%d", count, err == nil, r03LiveNumber(err))
		} else {
			t.Log("作成した一時表のDROP成功、存在件数=0")
		}
	}()
	dir := t.TempDir()
	var files []string
	for i := 1; i <= 2; i++ {
		path := filepath.Join(dir, fmt.Sprintf("insert%d.sql", i))
		writeTestFile(t, path, fmt.Sprintf("INSERT INTO %s (item_key,item_value) VALUES (/*k%d*/0,/*v%d*/0)", table, i, i))
		files = append(files, path)
	}
	first := fmt.Sprintf("nyanRunSQL(%q, nyanAllParams);\n", files[0])
	second := fmt.Sprintf("nyanRunSQL(%q, nyanAllParams);\n", files[1])
	const success = "\n({success:true,status:200,result:{}})"
	script := writeTestScript(t, first+second+success)
	catchScript := writeTestScript(t, first+"try {"+second+"} catch (e) { nyanAllParams.caught = true; }"+success)
	var committed []r07Row
	for _, tc := range []r07Case{
		{"複数SQL正常", false, false, r07Row{11, 101}, r07Row{12, 102}},
		{"共有JS正常", true, false, r07Row{21, 201}, r07Row{22, 202}},
		{"複数SQL重複", false, false, r07Row{31, 301}, r07Row{31, 302}},
		{"共有JS重複", true, false, r07Row{41, 401}, r07Row{41, 402}},
		{"共有JS例外捕捉", true, true, r07Row{51, 501}, r07Row{51, 502}},
	} {
		if !t.Run(tc.name, func(t *testing.T) {
			r07CheckRows(t, ctx, a, table, "要求前", committed)
			js := script
			if tc.caught {
				js = catchScript
			}
			r07CheckRequest(t, ctx, tc, files, js, observer)
			if tc.first[0] != tc.second[0] {
				committed = append(committed, tc.first, tc.second)
			}
			r07CheckRows(t, ctx, a, table, "要求後", committed)
			r03LiveInUse(t, pool, 1)
		}) {
			return
		}
	}
}

func TestR07LiveTransaction(t *testing.T) {
	path, explicit := os.LookupEnv("NYANQL_SQLSERVER_TRANSACTION_CONFIG")
	if !explicit {
		t.Skip("専用SQL Serverでのトランザクション試験は端末から明示的に実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	p, err := sqlServerParams(cfg)
	if err != nil {
		t.Fatal("専用DBの接続設定が不正")
	}
	pool := sql.OpenDB(r03LiveConnector{&sqlServerConnector{p, sqlServerConnectionTimeout}})
	defer pool.Close()
	configureDBPool(pool, cfg)
	r07Transactions(t, pool, true)
}

// SQLiteのファイルDBで本当に書込み・確定・取消しを行う。実際の主キー違反だけを模擬番号に置き換える。
type r07SQLiteConnector string

func (c r07SQLiteConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }
func (c r07SQLiteConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(string(c))
	if err != nil {
		return nil, err
	}
	return r07SQLiteConn{conn.(*sqlite3.SQLiteConn)}, nil
}

type r07SQLiteConn struct{ *sqlite3.SQLiteConn }

func (c r07SQLiteConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.SQLiteConn.ExecContext(ctx, q, args)
	if trace, ok := ctx.Value(r07TraceKey{}).(*r07Trace); ok {
		var constraint sqlite3.Error
		if errors.As(err, &constraint) && constraint.ExtendedCode == sqlite3.ErrConstraintPrimaryKey {
			err = mssql.Error{Number: 2627}
		}
		trace.record(2, args, err)
	}
	return res, err
}
func TestR07TransactionPlan(t *testing.T) {
	pool := sql.OpenDB(r07SQLiteConnector(filepath.Join(t.TempDir(), "r07.db")))
	defer pool.Close()
	pool.SetMaxOpenConns(2)
	pool.SetMaxIdleConns(2)
	r07Transactions(t, pool, false)
}

func TestR07ConstraintNumbers(t *testing.T) {
	for _, tc := range []struct {
		number int32
		all    []mssql.Error
		wantPK bool
	}{
		{2627, nil, true},
		{3621, []mssql.Error{{Number: 2627}, {Number: 3621}}, true},
		{3621, nil, false},
		{1205, []mssql.Error{{Number: 2627}, {Number: 1205}}, false},
	} {
		var trace r07Trace
		trace.record(2, nil, mssql.Error{Number: tc.number, All: tc.all})
		jsErr := fmt.Errorf("script execution error: %s", (&sqlServerExecutionError{number: tc.number}).Error())
		if trace[0].primaryKey != tc.wantPK || trace[0].number != tc.number || r07ProductNumber(jsErr) != tc.number {
			t.Errorf("主キー違反の識別またはJSの公開番号不一致 期待=%d,%t 実測=%d,%t,JS番号%d", tc.number, tc.wantPK, trace[0].number, trace[0].primaryKey, r07ProductNumber(jsErr))
		}
	}
}

// C01〜C08の観測は要求contextにだけ付ける。記録は要求のgoroutineが書き、
// 先頭行の通知または終了通知を受けた後にだけ試験側が読む。
type t08Key struct{}
type t08Read struct {
	session  int64
	physical driver.Conn
	query    string
	args     []driver.NamedValue
	row      []driver.Value
}
type t08Request struct {
	ctx           context.Context
	cancel        context.CancelFunc
	ready         chan int64
	release       chan struct{}
	done          chan struct{}
	reads         []*t08Read
	inserts       r07Trace
	body          []byte
	err           error
	create        string
	created       bool
	begins        int64
	observerReady chan struct{}
}

func (r *t08Request) observe(ctx context.Context, session int64, physical driver.Conn, query string, args []driver.NamedValue) func([]driver.Value) {
	read := &t08Read{session: session, physical: physical, query: query, args: append([]driver.NamedValue(nil), args...)}
	r.reads = append(r.reads, read)
	first := len(r.reads) == 1
	return func(row []driver.Value) {
		// 対象SELECTの列は整数と文字列のみ。
		read.row = append([]driver.Value(nil), row...)
		if first && r.ready != nil {
			r.ready <- session
			select {
			case <-r.release:
			case <-ctx.Done():
			}
		}
	}
}

// C04の正常要求が借りた物理接続で、実際のBeginTxの直前に試験表だけを作る。
// 作成後は製品Txが同じ接続を保持する。試験側でTxを開始・確定しない。
func t08SetupBeforeBegin(ctx context.Context, c driver.ConnPrepareContext) error {
	r, _ := ctx.Value(t08Key{}).(*t08Request)
	if r == nil || r.create == "" {
		return nil
	}
	stmt, err := c.PrepareContext(ctx, r.create)
	if err != nil {
		return err
	}
	_, err = stmt.(driver.StmtExecContext).ExecContext(ctx, nil)
	r.created = err == nil
	return errors.Join(err, stmt.Close())
}

// 成功側の本物のCOMMITが完了した後、照合側が空いた接続を取得するまで
// プールへの返却だけを待たせる。二つの書込みやCOMMIT/ROLLBACKの順序は拘束しない。
type t08Committed struct {
	driver.Tx
	request *t08Request
}

func (tx t08Committed) Commit() error {
	err := tx.Tx.Commit()
	if err == nil {
		select {
		case <-tx.request.observerReady:
		case <-tx.request.ctx.Done():
		}
	}
	return err
}
func t08Begin(ctx context.Context, c interface {
	driver.ConnPrepareContext
	driver.ConnBeginTx
}, opts driver.TxOptions) (driver.Tx, error) {
	if err := t08SetupBeforeBegin(ctx, c); err != nil {
		return nil, err
	}
	tx, err := c.BeginTx(ctx, opts)
	r, _ := ctx.Value(t08Key{}).(*t08Request)
	if err == nil && r != nil {
		r.begins++
		if r.observerReady != nil {
			return t08Committed{tx, r}, nil
		}
	}
	return tx, err
}

type t08Connector struct{ r03LiveConnector }
type t08Conn struct{ r03LiveConn }

func (c t08Connector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.r03LiveConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return t08Conn{raw.(r03LiveConn)}, nil
}
func (c t08Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return t08Begin(ctx, c.sqlServerConn, opts)
}

type t08Stmt struct {
	*mssql.Stmt
	conn    t08Conn
	query   string
	request *t08Request
}

func (c t08Conn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	stmt, err := c.r03LiveConn.PrepareContext(ctx, q)
	r, _ := ctx.Value(t08Key{}).(*t08Request)
	if err != nil || r == nil {
		return stmt, err
	}
	return t08Stmt{stmt.(*mssql.Stmt), c, q, r}, nil
}
func (s t08Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	first := s.request.observe(ctx, s.conn.session, s.conn.sqlServerConn, s.query, args)
	rows, err := s.Stmt.QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	return &r03LiveRows{rows.(*mssql.Rows), first}, nil
}
func (s t08Stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	res, err := s.Stmt.ExecContext(ctx, args)
	s.request.inserts.record(s.conn.session, args, err)
	return res, err
}

// オフラインではSQLiteの接続ごとの自動コミット状態を読み、SQL Serverの
// システム関数と結果列メタデータのみ置き換える。確定行はファイルDBから読む。
type t08SQLiteConnector struct {
	r07SQLiteConnector
	mu   sync.Mutex
	next int64
}
type t08SQLiteConn struct {
	*sqlite3.SQLiteConn
	session int64
}

func (c *t08SQLiteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.r07SQLiteConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	return &t08SQLiteConn{raw.(r07SQLiteConn).SQLiteConn, c.next}, nil
}
func (c *t08SQLiteConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return t08Begin(ctx, c.SQLiteConn, opts)
}

type t08SQLiteRows struct {
	driver.Rows
	first func([]driver.Value)
}

func (r *t08SQLiteRows) Next(dst []driver.Value) error {
	err := r.Rows.Next(dst)
	if err == nil && r.first != nil {
		r.first(dst)
		r.first = nil
	}
	return err
}
func (r *t08SQLiteRows) ColumnTypeDatabaseTypeName(i int) string {
	if r.Columns()[i] == "label" {
		return "NVARCHAR"
	}
	return "INT"
}
func (c *t08SQLiteConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	state := "0"
	if !c.AutoCommit() {
		state = "1"
	}
	local := strings.NewReplacer("@@SPID", strconv.FormatInt(c.session, 10), "@@TRANCOUNT", state, "XACT_STATE()", state).Replace(q)
	var first func([]driver.Value)
	if r, _ := ctx.Value(t08Key{}).(*t08Request); r != nil {
		first = r.observe(ctx, c.session, c, q, args)
	}
	rows, err := c.SQLiteConn.QueryContext(ctx, local, args)
	if err != nil {
		return nil, err
	}
	return &t08SQLiteRows{rows, first}, nil
}
func (c *t08SQLiteConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.SQLiteConn.ExecContext(ctx, q, args)
	if r, _ := ctx.Value(t08Key{}).(*t08Request); r != nil {
		var constraint sqlite3.Error
		if errors.As(err, &constraint) && constraint.ExtendedCode == sqlite3.ErrConstraintPrimaryKey {
			err = mssql.Error{Number: 2627}
		}
		r.inserts.record(c.session, args, err)
	}
	return res, err
}

const t08Projection = "SELECT CAST(/*id*/0 AS int) AS request_id, CAST(/*label*/'x' AS nvarchar(80)) AS label, CAST(@@SPID AS int) AS session_id, @@TRANCOUNT AS depth WHERE /*id*/0 IN (/*ids*/0)"

type t08Files struct {
	one, two, script, health string
	snapshot                 *APIConfigSnapshot
}

func t08MakeFiles(t *testing.T) t08Files {
	dir := t.TempDir()
	f := t08Files{one: filepath.Join(dir, "one.sql"), two: filepath.Join(dir, "two.sql"), health: filepath.Join(dir, "health.sql")}
	writeTestFile(t, f.one, t08Projection)
	writeTestFile(t, f.two, strings.ReplaceAll(t08Projection, "*/", "2*/"))
	writeTestFile(t, f.health, r03LiveHealth)
	f.snapshot = newAPIConfigSnapshot(map[string]APIConfig{"child": {SQL: []string{f.two}}}, filepath.Join(dir, "api.json"), [32]byte{})
	f.script = writeTestScript(t, fmt.Sprintf(`globalThis.requestLabel = nyanAllParams.label;
const first = nyanRunSQL(%q, nyanAllParams)[0];
const child = nyanCallMe({api:"child", id2:nyanAllParams.id2, label2:nyanAllParams.label2, ids2:nyanAllParams.ids2});
const last = nyanRunSQL(%q, {id:nyanAllParams.id, label:globalThis.requestLabel, ids:nyanAllParams.ids})[0];
({success:true,status:200,result:[first,child.result[0],last]})`, f.one, f.one))
	return f
}

type t08Group struct {
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
}

func t08NewGroup(parent context.Context) *t08Group {
	ctx, stop := context.WithTimeout(parent, 20*time.Second)
	return &t08Group{ctx: ctx, stop: stop}
}
func (g *t08Group) close() { g.stop(); g.wg.Wait() }

type t08Run func(context.Context) ([]byte, error)

func (g *t08Group) start(run t08Run, hold bool, create string) *t08Request {
	ctx, cancel := context.WithTimeout(g.ctx, 15*time.Second)
	r := &t08Request{ctx: ctx, cancel: cancel, done: make(chan struct{}), create: create}
	if create != "" {
		r.observerReady = make(chan struct{})
	}
	if hold {
		r.ready = make(chan int64, 1)
		r.release = make(chan struct{})
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		defer close(r.done)
		defer cancel()
		r.body, r.err = run(context.WithValue(ctx, t08Key{}, r))
	}()
	return r
}

func (r *t08Request) first(t *testing.T) int64 {
	t.Helper()
	select {
	case spid := <-r.ready:
		return spid
	case <-r.done:
		t.Fatalf("先頭行の同期前に要求終了 取得行=%d SQL Server番号=%d エラー種別=%T", len(r.reads), r07ProductNumber(r.err), r.err)
	case <-r.ctx.Done():
		t.Fatalf("先頭行の同期期限 %v", r.ctx.Err())
	}
	return 0
}
func (r *t08Request) wait(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(18 * time.Second):
		t.Fatal("製品要求の終了を期限内に確認できません")
	}
}

func t08Overlap(t *testing.T, a, b int64) {
	t.Helper()
	s := db.Stats()
	t.Logf("両要求の先頭行 SPID=%d,%d InUse=%d Open=%d 上限=%d", a, b, s.InUse, s.OpenConnections, s.MaxOpenConnections)
	if a <= 0 || b <= 0 || a == b || s.InUse != 2 || s.OpenConnections != 2 || s.MaxOpenConnections != 2 {
		t.Fatal("2つの異なる接続で実行の重なりを確認できません")
	}
}

// 各呼出し専用のmapと配列。2要求の配列長も変える。
func t08Params(id int64) map[string]any {
	label := fmt.Sprintf("要求%d・山田'O", id)
	ids := []int64{id}
	if id%2 == 0 {
		ids = []int64{-1, id, -2}
	}
	return map[string]any{"id": id, "label": label, "ids": ids, "id2": id + 100, "label2": label + "・子", "ids2": []int64{id + 100}}
}

func (f t08Files) run(route string, id int64) t08Run {
	return func(ctx context.Context) ([]byte, error) {
		params := t08Params(id)
		if route == "C02" {
			body, err := runScriptInExecution(ctx, f.snapshot, []string{f.script}, params, APIRuntimeConfig{}, false, nil)
			return []byte(body), err
		}
		files := []string{f.one}
		if route == "C03" {
			files = append(files, f.two)
		}
		return executeSQLAPIInExecution(ctx, route, files, params, nil)
	}
}

type t08Row struct {
	ID      int64  `json:"request_id"`
	Label   string `json:"label"`
	Session int64  `json:"session_id"`
	Depth   int64  `json:"depth"`
}

func t08CheckRead(t *testing.T, call *t08Read, p map[string]any, suffix string, session, depth int64) t08Row {
	t.Helper()
	id, label := p["id"+suffix].(int64), p["label"+suffix].(string)
	ids := p["ids"+suffix].([]int64)
	values := []any{id, label, id}
	var slots []string
	for i, v := range ids {
		values = append(values, v)
		slots = append(slots, fmt.Sprintf("@p%d", 4+i))
	}
	wantSQL := "SELECT CAST(@p1 AS int) AS request_id, CAST(@p2 AS nvarchar(80)) AS label, CAST(@@SPID AS int) AS session_id, @@TRANCOUNT AS depth WHERE @p3 IN (" + strings.Join(slots, ",") + ")"
	var args []driver.NamedValue
	for i, v := range values {
		args = append(args, driver.NamedValue{Ordinal: i + 1, Value: v})
	}
	wantRow := []driver.Value{id, label, session, depth}
	if call.session != session || call.query != wantSQL || !reflect.DeepEqual(call.args, args) || !reflect.DeepEqual(call.row, wantRow) {
		t.Errorf("要求%dの結果・別引数 期待=%v 引数=%v 実測=%v 引数=%v SPID=%d SQL一致=%t", id, wantRow, args, call.row, call.args, call.session, call.query == wantSQL)
	}
	t.Logf("SELECTの先頭行=%v SPID=%d 別引数%d個", call.row, call.session, len(call.args))
	return t08Row{id, label, session, depth}
}
func t08CheckResult(t *testing.T, r *t08Request, route string, id, session int64) {
	t.Helper()
	r.wait(t)
	p := t08Params(id) // 製品に渡したmapとは独立した期待値。
	steps := []string{""}
	var depth int64
	switch route {
	case "C02":
		steps = []string{"", "2", ""}
		depth = 1
	case "C03":
		steps = []string{"", "2"}
		depth = 1
	}
	if r.begins != depth {
		t.Errorf("要求%v BeginTx成功回数 期待%d 実測%d", p["id"], depth, r.begins)
	}
	if r.err != nil || len(r.reads) != len(steps) || len(r.inserts) != 0 {
		t.Fatalf("%s 要求%v 成功・SELECT%d回を期待 実測=%d回 エラー種別=%T 番号=%d", route, p["id"], len(steps), len(r.reads), r.err, r07ProductNumber(r.err))
	}
	var want, got []t08Row
	for i, suffix := range steps {
		want = append(want, t08CheckRead(t, r.reads[i], p, suffix, session, depth))
	}
	if route != "C02" {
		want = want[len(want)-1:]
	}
	if !r03LiveResult(r.body, &got) || !reflect.DeepEqual(got, want) {
		t.Errorf("%s 製品の返却行 期待=%v 実測=%v", route, want, got)
	}
}

func t08Recovery(t *testing.T, f t08Files, keep driver.Conn) {
	t.Helper()
	g := t08NewGroup(context.Background())
	defer g.close()
	run := func(ctx context.Context) ([]byte, error) {
		return executeSQLAPIInExecution(ctx, "recovery", []string{f.health}, nil, nil)
	}
	a, b := g.start(run, true, ""), g.start(run, true, "")
	u, v := a.first(t), b.first(t)
	t08Overlap(t, u, v)
	close(a.release)
	close(b.release)
	found := false
	for _, r := range []*t08Request{a, b} {
		r.wait(t)
		if len(r.reads) != 1 {
			t.Fatalf("回復要求のQuery回数 期待1 実測%d", len(r.reads))
		}
		read := r.reads[0]
		found = found || read.physical == keep
		detail, ok := r03LiveHealthResult(r.body, r.err, read.session, 0)
		t.Log("独立した回復要求", detail)
		if !ok {
			t.Error("回復要求の値1・トランザクション数0・状態0のいずれかが不一致")
		}
	}
	if keep != nil && !found {
		t.Error("取消し対象外の物理接続を再利用できません")
	}
	r03LiveInUse(t, db, 0)
}

func t08Cancelled(t *testing.T, r *t08Request, reads int) {
	t.Helper()
	r.wait(t)
	t.Logf("取消し応答 context.Canceled=%t 応答バイト=%d Query=%d Exec=%d", errors.Is(r.err, context.Canceled), len(r.body), len(r.reads), len(r.inserts))
	if !errors.Is(r.err, context.Canceled) || errors.Is(r.err, context.DeadlineExceeded) || r07ProductNumber(r.err) != 0 || len(r.body) != 0 || len(r.reads) != reads || len(r.inserts) != 0 {
		t.Fatalf("明示取消し・空本文・Query%d回・Exec0回を期待 エラー種別=%T 番号=%d", reads, r.err, r07ProductNumber(r.err))
	}
}

// 2要求が先頭行を保有したまま、database/sqlが後続要求を待機キューに入れるまで待つ。
func t08AwaitWaiters(t *testing.T, ctx context.Context, before sql.DBStats, waiters []*t08Request) {
	t.Helper()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		s := db.Stats()
		if s.OpenConnections != 2 || s.InUse != 2 {
			t.Fatalf("接続待機中 Open/InUse 期待2/2 実測%d/%d", s.OpenConnections, s.InUse)
		}
		for _, r := range waiters {
			select {
			case <-r.done:
				t.Fatalf("待機確認前に後続要求が終了 エラー種別=%T", r.err)
			default:
			}
		}
		n := s.WaitCount - before.WaitCount
		if n == int64(len(waiters)) {
			t.Logf("後続%d件が待機中 WaitCount差=%d Open=%d InUse=%d", len(waiters), n, s.OpenConnections, s.InUse)
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("接続待機の期限 期待%d 実測%d", len(waiters), n)
		case <-tick.C:
		}
	}
}

func t08Conflict(t *testing.T, g *t08Group, f t08Files, live bool) {
	t.Helper()
	var nonce [16]byte
	rand.Read(nonce[:])
	name := "##nyanql_r07_" + hex.EncodeToString(nonce[:])
	table := "[" + name + "]"
	dir := t.TempDir()
	files := []string{f.one}
	for i := 1; i <= 2; i++ {
		path := filepath.Join(dir, fmt.Sprintf("insert%d.sql", i))
		writeTestFile(t, path, fmt.Sprintf("INSERT INTO %s (item_key,item_value) VALUES (/*k%d*/0,/*v%d*/0)", table, i, i))
		files = append(files, path)
	}
	var owner *t08Request
	var observer *sql.Conn
	t.Cleanup(func() {
		// groupの終了後なので、CREATEの成否を読み、失敗時も使用可能な枠で後始末できる。
		if owner == nil || !owner.created {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		var err error
		drop := "DROP TABLE "
		if observer == nil {
			drop = "DROP TABLE IF EXISTS " // 途中失敗時は生成元セッションが既に解放された可能性がある。
			observer, err = db.Conn(ctx)
		}
		if err != nil {
			t.Errorf("C04 DROP用接続取得失敗 番号=%d", r03LiveNumber(err))
			return
		}
		defer func() {
			if err := observer.Close(); err != nil {
				t.Errorf("照合用接続の返却失敗 番号=%d", r03LiveNumber(err))
			}
		}()
		if _, err := observer.ExecContext(ctx, drop+table); err != nil {
			t.Errorf("C04 DROP失敗 番号=%d", r03LiveNumber(err))
			return
		}
		q := "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=@p1"
		if live {
			q = "SELECT CASE WHEN OBJECT_ID(N'tempdb..'+@p1,N'U') IS NULL THEN 0 ELSE 1 END"
		}
		var count int
		err = observer.QueryRowContext(ctx, q, name).Scan(&count)
		if err != nil || count != 0 {
			t.Errorf("C04 DROP後の存在件数 期待0 実測%d 番号=%d", count, r03LiveNumber(err))
			return
		}
		t.Log("C04 試験表の後始末成功、存在件数0")
	})
	writeParams := func(id int64, duplicate bool) map[string]any {
		p := t08Params(id)
		p["k1"], p["v1"], p["k2"], p["v2"] = id, id*10, id+1, id*10+1
		if duplicate {
			p["k2"] = id
		}
		return p
	}
	newWrite := func(id int64, duplicate bool) t08Run {
		return func(ctx context.Context) ([]byte, error) {
			return executeSQLAPIInExecution(ctx, "C04", files, writeParams(id, duplicate), nil)
		}
	}
	normal := newWrite(101, false)
	owner = g.start(normal, true, "CREATE TABLE "+table+" (item_key INT NOT NULL PRIMARY KEY, item_value INT NOT NULL)")
	a := owner.first(t)
	bad := newWrite(201, true)
	failed := g.start(bad, true, "")
	b := failed.first(t)
	t08Overlap(t, a, b)
	close(owner.release)
	close(failed.release)
	failed.wait(t)
	checkWrites := func(r *t08Request, params map[string]any, session int64, duplicate bool) {
		if r.begins != 1 {
			t.Errorf("C04 SPID%d BeginTx成功回数 期待1 実測%d", session, r.begins)
		}
		if len(r.reads) != 1 || len(r.inserts) != 2 {
			t.Errorf("C04 SPID%d SELECT/INSERT 期待1/2 実測%d/%d 番号=%d", session, len(r.reads), len(r.inserts), r07ProductNumber(r.err))
			return
		}
		t08CheckRead(t, r.reads[0], params, "", session, 1)
		for i, call := range r.inserts {
			want := r07Row{params[fmt.Sprintf("k%d", i+1)].(int64), params[fmt.Sprintf("v%d", i+1)].(int64)}
			bad := duplicate && i == 1
			t.Logf("C04 SPID%d INSERT%d キー・値=%v 成功=%t 番号=%d", call.session, i+1, call.row, !call.failed, call.number)
			if !call.bound || call.row != want || call.session != session || call.failed != bad || call.primaryKey != bad {
				t.Errorf("C04 INSERT%d 期待 SPID%d キー・値%v 主キー違反%t 実測%+v", i+1, session, want, bad, call)
			}
		}
		if duplicate {
			if r.err == nil || errors.Is(r.err, context.Canceled) || errors.Is(r.err, context.DeadlineExceeded) || len(r.body) != 0 || r07ProductNumber(r.err) != r.inserts[1].number {
				t.Errorf("C04 重複要求の代表番号 期待%d 実測%d 応答バイト%d", r.inserts[1].number, r07ProductNumber(r.err), len(r.body))
			}
		} else {
			var response SQLResponse
			if r.err != nil || json.Unmarshal(r.body, &response) != nil || !response.Success || response.Status != 200 || string(response.Result) != "{}" {
				t.Errorf("C04 正常要求の成功応答が不一致 状態%d 番号%d", response.Status, r07ProductNumber(r.err))
			}
		}
	}
	checkWrites(failed, writeParams(201, true), b, true)
	// Aはまだ製品処理中。空いた側だけを取り、AのCOMMIT後も生成元を再貸出ししない。
	var err error
	observer, err = db.Conn(g.ctx)
	if err != nil {
		t.Fatalf("C04 照合用接続の取得失敗 番号=%d", r03LiveNumber(err))
	}
	var actual int64
	if err := observer.QueryRowContext(g.ctx, r03LiveSessionSQL).Scan(&actual); err != nil || actual <= 0 || actual == a {
		t.Fatalf("C04 照合接続はAと別のSPIDを期待 A=%d 実測%d 番号=%d", a, actual, r03LiveNumber(err))
	}
	t.Logf("C04 生成元SPID=%d 照合用SPID=%d", a, actual)
	close(owner.observerReady)
	owner.wait(t)
	checkWrites(owner, writeParams(101, false), a, false)
	r07CheckRows(t, g.ctx, observer, table, "両要求終了後", []r07Row{{101, 1010}, {102, 1011}})
}

func t08Concurrency(t *testing.T, pool *sql.DB, live bool) {
	t.Helper()
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	defer func() { db, dbType = oldDB, oldType }()
	resetJavascriptInclude(t)
	f := t08MakeFiles(t)
	if live {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		var version, edition string
		var level int
		err := pool.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)),compatibility_level FROM sys.databases WHERE name=DB_NAME() AND name=@p1 AND ORIGINAL_LOGIN()=@p2`, "nyanql_sqlserver_test", "nyanql_probe_login").Scan(&version, &edition, &level)
		if err != nil {
			t.Fatalf("専用DB・ログインの照合失敗 番号=%d", r03LiveNumber(err))
		}
		t.Logf("SQL Server %s %s 互換性=%d 接続上限=%d", version, edition, level, pool.Stats().MaxOpenConnections)
	}
	for _, id := range []string{"C01", "C02", "C03", "C04", "C05", "C06", "C07", "C08"} {
		if !t.Run(id, func(t *testing.T) {
			var keep driver.Conn
			// C04のDROP・照合接続返却の後。C08は全ケース終了時の独立要求。
			t.Cleanup(func() { t08Recovery(t, f, keep) })
			if id == "C08" {
				return
			}
			g := t08NewGroup(t.Context())
			defer g.close()
			if id == "C04" {
				t08Conflict(t, g, f, live)
				return
			}

			routeA := id
			if id == "C05" {
				routeA = "C03" // 取消し対象は製品がTxを持つ複数SQL。
			}
			a, b := g.start(f.run(routeA, 1), true, ""), g.start(f.run(id, 2), true, "")
			u, v := a.first(t), b.first(t)
			t08Overlap(t, u, v)
			switch id {
			case "C05":
				a.cancel()
				t08Cancelled(t, a, 1)
				if a.begins != 1 {
					t.Fatalf("取消し対象のBeginTx成功回数 期待1 実測%d", a.begins)
				}
				t08CheckRead(t, a.reads[0], t08Params(1), "", u, 1)
				// 健全な要求が接続を保持したまま、取消し側の枠でも後続読取りが成功する。
				next := g.start(f.run(id, 3), false, "")
				next.wait(t)
				if len(next.reads) != 1 || next.reads[0].session == v {
					t.Fatal("取消し側の接続枠で後続SELECTを確認できません")
				}
				t08CheckResult(t, next, id, 3, next.reads[0].session)
				close(b.release)
				t08CheckResult(t, b, id, 2, v)
				keep = b.reads[0].physical
			case "C06", "C07":
				before := pool.Stats()
				requestIDs := []int64{3}
				if id == "C06" {
					requestIDs = append(requestIDs, 4)
				}
				var waiting []*t08Request
				for _, requestID := range requestIDs {
					waiting = append(waiting, g.start(f.run(id, requestID), false, ""))
				}
				t08AwaitWaiters(t, g.ctx, before, waiting)
				if id == "C07" {
					waiting[0].cancel()
					t08Cancelled(t, waiting[0], 0)
				}
				close(a.release)
				close(b.release)
				t08CheckResult(t, a, id, 1, u)
				t08CheckResult(t, b, id, 2, v)
				if id == "C06" {
					for i, r := range waiting {
						r.wait(t)
						if len(r.reads) != 1 || (r.reads[0].session != u && r.reads[0].session != v) {
							t.Fatalf("後続要求%dが先行接続を再利用できません エラー種別=%T", i+1, r.err)
						}
						t08CheckResult(t, r, id, requestIDs[i], r.reads[0].session)
					}
				}
				s := pool.Stats()
				n, d := s.WaitCount-before.WaitCount, s.WaitDuration-before.WaitDuration
				t.Logf("待機終了 WaitCount差=%d WaitDuration差=%v Open=%d InUse=%d", n, d, s.OpenConnections, s.InUse)
				if n != int64(len(waiting)) || d <= 0 || s.OpenConnections != 2 || s.InUse != 0 {
					t.Error("接続待機数・待機時間・返却後のプール状態が不一致")
				}
			default:
				close(a.release)
				close(b.release)
				t08CheckResult(t, a, id, 1, u)
				t08CheckResult(t, b, id, 2, v)
			}
		}) {
			return
		}
	}
}
func TestR07LiveConcurrency(t *testing.T) {
	path, explicit := os.LookupEnv("NYANQL_SQLSERVER_CONCURRENCY_CONFIG")
	if !explicit {
		t.Skip("専用SQL Serverでの同時実行試験は端末から明示実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	p, err := sqlServerParams(cfg)
	if err != nil {
		t.Fatal("専用DBの接続設定が不正")
	}
	pool := sql.OpenDB(t08Connector{r03LiveConnector{&sqlServerConnector{p, sqlServerConnectionTimeout}}})
	defer pool.Close()
	configureDBPool(pool, cfg)
	t08Concurrency(t, pool, true)
}
func TestR07ConcurrencyPlan(t *testing.T) {
	pool := sql.OpenDB(&t08SQLiteConnector{r07SQLiteConnector: r07SQLiteConnector(filepath.Join(t.TempDir(), "t08.db") + "?_busy_timeout=5000")})
	defer pool.Close()
	pool.SetMaxOpenConns(2)
	pool.SetMaxIdleConns(2)
	t08Concurrency(t, pool, false)
}

// TLSの下の試験用ソケット。内容を検査・複製せず、指定したドライバ操作の
// 最初のReadだけをDB照合まで保留する。切断後も実ソケットのエラーを返す。
type disconnectSocket struct {
	net.Conn
	readGate atomic.Pointer[disconnectRun]
	cut      atomic.Bool
}

func (s *disconnectSocket) Write(p []byte) (int, error) {
	n, err := s.Conn.Write(p)
	if gate := s.readGate.Load(); gate != nil && n > 0 && err == nil {
		gate.sent.Store(true)
	}
	return n, err
}
func (s *disconnectSocket) Read(p []byte) (int, error) {
	if gate := s.readGate.Swap(nil); gate != nil {
		gate.disconnect(s, true)
	}
	return s.Conn.Read(p)
}

type disconnectDialer struct {
	*sqlServerDialer
	addr   string
	socket *disconnectSocket
}

func (d *disconnectDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.socket != nil || addr != d.addr {
		return nil, errors.New("試験対象外のダイヤル")
	}
	conn, err := d.sqlServerDialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	d.socket = &disconnectSocket{Conn: conn}
	return d.socket, nil
}

type disconnectConnector struct {
	r03LiveConnector
	attempts, opened atomic.Int64
}
type disconnectConn struct {
	r03LiveConn
	socket        *disconnectSocket
	generation    int64
	closed        atomic.Bool
	resetAfterCut atomic.Int32
}

func (c *disconnectConnector) Connect(parent context.Context) (driver.Conn, error) {
	gen := c.attempts.Add(1)
	if gen == 1 { // 最初に専有するAには切断機構を付けない。
		conn, err := c.r03LiveConnector.Connect(parent)
		if err == nil {
			c.opened.Add(1)
		}
		return conn, err
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	d := &disconnectDialer{sqlServerDialer: &sqlServerDialer{ctx: ctx, host: c.params.Host}, addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(int(c.params.Port)))}
	m := mssql.NewConnectorConfig(c.params)
	m.Dialer = d
	raw, err := m.Connect(ctx)
	loggedIn := err == nil
	var physical *sqlServerConn
	var spid int64
	if loggedIn {
		err = raw.(driver.Pinger).Ping(ctx)
	}
	if err == nil {
		physical = &sqlServerConn{Conn: raw.(*mssql.Conn)}
		spid, err = r03LiveSessionID(ctx, physical)
	}
	for _, s := range d.sockets {
		s.stop()
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		for _, s := range d.sockets {
			s.Close()
		}
		if loggedIn {
			raw.Close()
		}
		return nil, safeSQLServerError(err)
	}
	c.opened.Add(1)
	return &disconnectConn{r03LiveConn: r03LiveConn{physical, spid}, socket: d.socket, generation: gen}, nil
}
func (c *disconnectConn) Close() error { c.closed.Store(true); return c.sqlServerConn.Close() }
func (c *disconnectConn) ResetSession(ctx context.Context) error {
	if c.socket.cut.Load() {
		c.resetAfterCut.Add(1)
	}
	return c.sqlServerConn.ResetSession(ctx)
}

type disconnectKey struct{}
type disconnectHealthKey struct{}
type disconnectCase struct {
	name string
	id   int64
	js   bool
}

var disconnectCases = []disconnectCase{
	{"D01", 101, false}, {"D02", 201, false}, {"D02", 202, true},
	{"D03", 301, false}, {"D04", 401, false}, {"D05", 501, false},
}

func (c disconnectCase) expected() []int64 {
	switch c.name {
	case "D03", "D04":
		return []int64{11}
	case "D05":
		return []int64{11, 22}
	default:
		return nil
	}
}

type disconnectCall struct {
	op        string
	gen       int64
	args      []driver.NamedValue
	ok        bool
	retryable bool
}
type disconnectRun struct {
	disconnectCase
	ctx                    context.Context
	rows                   func(context.Context, int64) ([]int64, error)
	target                 *disconnectConn
	armed, sent            atomic.Bool
	mu                     sync.Mutex
	calls                  []disconnectCall
	hit, closed, confirmed bool
	atCut                  []int64
	proofErr               error
	first                  bool
}

func (r *disconnectRun) record(op string, c *disconnectConn, args []driver.NamedValue, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, disconnectCall{op, c.generation, append([]driver.NamedValue(nil), args...), err == nil, errors.Is(err, driver.ErrBadConn)})
}
func (r *disconnectRun) arm(c *disconnectConn) {
	if c == r.target && r.armed.CompareAndSwap(false, true) {
		c.socket.readGate.Store(r)
	}
}

// Aのロック付きREAD COMMITTEDで、実際に要求が確定するまで有限期限で照合。
// 空なら送信直後の未確定状態かもしれない。余分な値・重複は期待に一致しない。
func (r *disconnectRun) disconnect(s *disconnectSocket, checkCommitted bool) {
	if s != r.target.socket || !s.cut.CompareAndSwap(false, true) {
		return
	}
	var got []int64
	var err error
	if checkCommitted {
		ctx, stop := context.WithTimeout(r.ctx, 5*time.Second)
		defer stop()
		want := r.expected()
		for {
			got, err = r.rows(ctx, r.id)
			if err != nil || len(got) >= len(want) {
				break
			}
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
			if err != nil {
				break
			}
		}
	}
	closeErr := s.Conn.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hit, r.closed = true, closeErr == nil
	r.confirmed = checkCommitted && r.sent.Load() && err == nil && reflect.DeepEqual(got, r.expected())
	r.atCut, r.proofErr = got, err
}

type disconnectStmt struct {
	*mssql.Stmt
	c *disconnectConn
	r *disconnectRun
}

func (c *disconnectConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	if use, _ := ctx.Value(disconnectHealthKey{}).(**disconnectConn); use != nil {
		*use = c
	}
	stmt, err := c.r03LiveConn.PrepareContext(ctx, q)
	r, _ := ctx.Value(disconnectKey{}).(*disconnectRun)
	if err != nil || r == nil {
		return stmt, err
	}
	return disconnectStmt{stmt.(*mssql.Stmt), c, r}, nil
}
func (s disconnectStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.r.name == "D03" {
		s.r.arm(s.c)
	}
	res, err := s.Stmt.ExecContext(ctx, args)
	s.r.record("Exec", s.c, args, err)
	return res, err
}
func (s disconnectStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	r := s.r
	if r.name == "D04" {
		r.arm(s.c)
	}
	rows, err := s.Stmt.QueryContext(ctx, args)
	r.record("Query", s.c, args, err)
	if err != nil || s.c != r.target || (r.name != "D01" && r.name != "D02") {
		return rows, err
	}
	return &r03LiveRows{rows.(*mssql.Rows), func(v []driver.Value) {
		switch r.name {
		case "D01":
			r.first = len(v) >= 2 && (v[0] == int64(1) || v[0] == int64(2)) && v[1] == s.c.session
		case "D02":
			r.first = reflect.DeepEqual(v, []driver.Value{int64(11), int64(1)})
		}
		if r.first {
			r.disconnect(s.c.socket, false)
		}
	}}, nil
}

type disconnectTx struct {
	driver.Tx
	c *disconnectConn
	r *disconnectRun
}

func (c *disconnectConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.sqlServerConn.BeginTx(ctx, opts)
	r, _ := ctx.Value(disconnectKey{}).(*disconnectRun)
	if r == nil {
		return tx, err
	}
	r.record("Begin", c, nil, err)
	if err != nil {
		return nil, err
	}
	return disconnectTx{tx, c, r}, nil
}
func (tx disconnectTx) Commit() error {
	if tx.r.name == "D05" {
		tx.r.arm(tx.c)
	}
	err := tx.Tx.Commit()
	tx.r.record("Commit", tx.c, nil, err)
	return err
}
func (tx disconnectTx) Rollback() error {
	err := tx.Tx.Rollback()
	tx.r.record("Rollback", tx.c, nil, err)
	return err
}

type disconnectFiles struct{ stream, nowait, one, two, own, output, js, health string }

func disconnectSQLFiles(t *testing.T, table string) disconnectFiles {
	dir := t.TempDir()
	file := func(name, sql string) string {
		p := filepath.Join(dir, name+".sql")
		writeTestFile(t, p, sql)
		return p
	}
	stream := r03LiveSelectPrefix + table
	const tail = " WHERE request_id = /*id*/0 OPTION (MAXDOP 1)"
	insert := "INSERT INTO " + table + " (request_id,item_value) "
	values := "VALUES (/*id*/0,/*v1*/0)"
	f := disconnectFiles{
		stream: file("stream", stream+" WITH (READCOMMITTEDLOCK)"+tail),
		nowait: file("nowait", stream+" WITH (READCOMMITTEDLOCK, NOWAIT)"+tail),
		one:    file("first", insert+values),
		two:    file("second", insert+"VALUES (/*id*/0,/*v2*/0)"),
		own:    file("own", "SELECT item_value, @@TRANCOUNT AS depth FROM "+table+" WHERE request_id=/*id*/0"),
		output: file("output", insert+"OUTPUT INSERTED.item_value "+values),
		health: file("health", r03LiveHealth),
	}
	f.js = writeTestScript(t, fmt.Sprintf("nyanRunSQL(%q,nyanAllParams); nyanRunSQL(%q,nyanAllParams); nyanRunSQL(%q,nyanAllParams);", f.one, f.own, f.two))
	return f
}
func (f disconnectFiles) run(ctx context.Context, tc disconnectCase) ([]byte, error) {
	params := map[string]any{"id": tc.id, "v1": int64(11), "v2": int64(22)}
	if tc.js {
		result, err := runScriptInExecution(ctx, newAPIConfigSnapshot(nil, "", [32]byte{}), []string{f.js}, params, APIRuntimeConfig{}, false, nil)
		return []byte(result), err
	}
	var files []string
	switch tc.name {
	case "D01":
		files = []string{f.stream}
	case "D02":
		files = []string{f.one, f.own, f.two}
	case "D03":
		files = []string{f.one}
	case "D04":
		files = []string{f.output}
	case "D05":
		files = []string{f.one, f.two}
	}
	return executeSQLAPIInExecution(ctx, "disconnect", files, params, nil)
}
func disconnectHealth(t *testing.T, f disconnectFiles, observer int64) *disconnectConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var use *disconnectConn
	body, err := executeSQLAPIInExecution(context.WithValue(ctx, disconnectHealthKey{}, &use), "recovery", []string{f.health}, nil, nil)
	if use == nil {
		t.Fatalf("D06 Bの接続取得・文準備に失敗 番号=%d エラー種別=%T", r03LiveNumber(err), err)
	}
	detail, ok := r03LiveHealthResult(body, err, use.session, int(observer))
	t.Logf("D06 B物理世代=%d %s", use.generation, detail)
	if !ok {
		t.Fatal("D06 値1・トランザクション数0・状態0の照合失敗")
	}
	r03LiveInUse(t, db, 1)
	return use
}

func (r *disconnectRun) check(t *testing.T, body []byte, err error, table string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var ops []string
	for _, call := range r.calls {
		ops = append(ops, call.op)
		if call.gen != r.target.generation {
			t.Errorf("要求を別の物理接続で試行 世代=%d 期待=%d", call.gen, r.target.generation)
		}
	}
	var expected []string
	switch r.name {
	case "D01", "D04":
		expected = []string{"Query"}
	case "D02":
		expected = []string{"Begin", "Exec", "Query"}
		if len(ops) == 5 {
			expected = append(expected, "Exec")
		}
		expected = append(expected, "Rollback")
	case "D03":
		expected = []string{"Exec"}
	case "D05":
		expected = []string{"Begin", "Exec", "Exec", "Commit"}
	}
	t.Logf("%s JS=%t 論理要求ID=%d B世代=%d SPID=%d 操作順=%v 切断=%t 先頭行=%t 応答待ちの送信=%t 切断前確定=%v 照合エラー種別=%T", r.name, r.js, r.id, r.target.generation, r.target.session, ops, r.closed, r.first, r.sent.Load(), r.atCut, r.proofErr)
	if !reflect.DeepEqual(ops, expected) {
		t.Errorf("操作順・試行回数 期待=%v 実測=%v", expected, ops)
	}
	for i, call := range r.calls {
		t.Logf("操作%d %s 世代=%d 成功=%t ErrBadConn=%t", i+1, call.op, call.gen, call.ok, call.retryable)
		var want []driver.NamedValue
		switch call.op {
		case "Exec", "Query":
			want = []driver.NamedValue{{Ordinal: 1, Value: r.id}}
			if call.op == "Exec" || r.name == "D04" {
				value := int64(11)
				if (r.name == "D05" && i == 2) || (r.name == "D02" && i == 3) {
					value = 22
				}
				want = append(want, driver.NamedValue{Ordinal: 2, Value: value})
			}
		}
		if !reflect.DeepEqual(call.args, want) {
			t.Errorf("操作%d %sの別引数が不一致 期待=%v", i+1, call.op, want)
		}
		// D01はRows.Nextで失敗。D02は先行Execと自分の未確定行を読むQueryが成功。
		ok := call.op == "Begin" || r.name == "D01" || (r.name == "D02" && (i == 1 || i == 2)) || (r.name == "D05" && call.op == "Exec")
		if call.op != "Rollback" && call.ok != ok {
			t.Errorf("操作%d %s 期待成功=%t 実測成功=%t", i+1, call.op, ok, call.ok)
		}
	}
	readLoss := r.name == "D01" || r.name == "D02"
	if !r.hit || !r.closed || (readLoss && !r.first) || (!readLoss && !r.confirmed) {
		t.Error("切断段階を確定できません。送信前または確定不明を応答喪失として計上しません")
	}
	t.Logf("製品要求 失敗=%t 本文バイト=%d 公開番号=%d", err != nil, len(body), r07ProductNumber(err))
	if err == nil || len(body) != 0 || r.ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r07ProductNumber(err) != 0 {
		t.Error("期待する通信断エラー・空本文が得られません")
		return
	}
	public := err.Error()
	var network *net.OpError
	if !strings.Contains(public, "SQL ServerのSQL実行に失敗しました") || errors.As(err, &network) {
		t.Error("製品の保護された実行エラーを確認できません")
	}
	for _, private := range []string{table, "##nyanql_", "INSERT INTO", "SELECT ", "127.0.0.1", "nyanql_probe_login", "nyanql_sqlserver_test", "sqlserver://", "closed network connection", "broken pipe", "connection reset by peer"} {
		if strings.Contains(public, private) {
			t.Error("公開エラーにSQL・接続情報またはソケットの原文が含まれます")
			break
		}
	}
}

type disconnectLab struct {
	connector *disconnectConnector
	files     disconnectFiles
	table     string
	observer  int64
	values    func(context.Context, int64) ([]int64, error)
	lock      func(*testing.T, context.Context, int64) func()
	active    *disconnectConn
}

func (l *disconnectLab) exercise(t *testing.T, tc disconnectCase) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 18*time.Second)
	defer stop()
	old := l.active
	attempts, opens := l.connector.attempts.Load(), l.connector.opened.Load()
	r := &disconnectRun{disconnectCase: tc, ctx: ctx, target: old, rows: l.values}
	initial, err := l.values(ctx, tc.id)
	if err != nil || len(initial) != 0 {
		t.Fatalf("開始時の確定行 期待0件 実測=%v 番号=%d", initial, r03LiveNumber(err))
	}
	unlock := func() {}
	if tc.name == "D01" && l.lock != nil {
		unlock = l.lock(t, ctx, tc.id)
		defer unlock()
	}
	// 製品の期限・切断段階の成立と区別する最終打切り。ハング時にもBだけを解放する。
	finished := make(chan struct{})
	timer := context.AfterFunc(ctx, func() { defer close(finished); old.socket.Conn.Close() })
	defer func() {
		if !timer() {
			<-finished
		}
	}()
	body, err := l.files.run(context.WithValue(ctx, disconnectKey{}, r), tc)
	r.check(t, body, err, l.table)
	unlock()
	if l.connector.attempts.Load() != attempts || l.connector.opened.Load() != opens {
		t.Error("論理要求の実行中に物理接続の再取得を検出")
	}
	verify, end := context.WithTimeout(context.Background(), 8*time.Second)
	got, readErr := l.values(verify, tc.id)
	end()
	if readErr != nil || !reflect.DeepEqual(got, tc.expected()) {
		t.Errorf("通信断後の確定行 期待=%v 実測=%v 読取成功=%t 番号=%d", tc.expected(), got, readErr == nil, r03LiveNumber(readErr))
	}
	t.Logf("通信断後の確定件数=%d 値=%v 期待=%v", len(got), got, tc.expected())

	l.active = disconnectHealth(t, l.files, l.observer)
	dials, newConns := l.connector.attempts.Load()-attempts, l.connector.opened.Load()-opens
	t.Logf("D06 物理接続試行差=%d 生成差=%d 旧世代=%d 新世代=%d 旧接続解放=%t 切断後の再貸出し=%d", dials, newConns, old.generation, l.active.generation, old.closed.Load(), old.resetAfterCut.Load())
	if dials != 1 || newConns != 1 || l.active.generation <= old.generation || !old.closed.Load() || old.resetAfterCut.Load() != 0 {
		t.Error("破損したBの破棄と後続要求での新規物理接続を確認できません")
	}
}
func (l *disconnectLab) cases(t *testing.T) {
	t.Helper()
	l.active = disconnectHealth(t, l.files, l.observer)
	for _, id := range []string{"D01", "D02", "D03", "D04", "D05", "D06"} {
		if !t.Run(id, func(t *testing.T) {
			if id == "D06" {
				use := disconnectHealth(t, l.files, l.observer)
				if use != l.active {
					t.Error("最終の独立要求が回復済みの接続を使用できません")
				}
				return
			}
			for _, tc := range disconnectCases {
				if tc.name != id {
					continue
				}
				if id == "D02" {
					route := "複数SQL"
					if tc.js {
						route = "共有JS"
					}
					if !t.Run(route, func(t *testing.T) { l.exercise(t, tc) }) {
						return
					}
				} else {
					l.exercise(t, tc)
				}
			}
		}) {
			return
		}
	}
}

// 値の重複も1行ずつ読む。読取りエラーの途中結果を確定状態に使用しない。
func disconnectValues(ctx context.Context, a *sql.Conn, table string, id int64) ([]int64, error) {
	rows, err := a.QueryContext(ctx, "SELECT item_value FROM "+table+" WITH (READCOMMITTEDLOCK) WHERE request_id=@p1 ORDER BY row_id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return values, nil
}
func disconnectLock(t *testing.T, ctx context.Context, a *sql.Conn, l *disconnectLab, id int64) func() {
	t.Helper()
	// 生成元Aのトランザクションは製品要求から独立。WAITの根拠をNOWAITでも検査する。
	tx, err := a.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("D01 制御Tx開始失敗 番号=%d", r03LiveNumber(err))
	}
	unlock := sync.OnceFunc(func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("D01 制御行のROLLBACK失敗 番号=%d", r03LiveNumber(err))
		}
	})
	t.Cleanup(unlock)
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+l.table+" WITH (ROWLOCK,XLOCK) (request_id,item_value) VALUES (@p1,@p2)", id, 99); err != nil {
		t.Fatalf("D01 ロック用行の作成失敗 番号=%d", r03LiveNumber(err))
	}
	checkLock := func() {
		var depth, state, count int
		err := tx.QueryRowContext(ctx, "SELECT @@TRANCOUNT, XACT_STATE(), (SELECT COUNT(*) FROM "+l.table+" WHERE request_id=@p1)", id).Scan(&depth, &state, &count)
		if err != nil || depth != 1 || state != 1 || count != 1 {
			t.Errorf("D01 制御Tx・状態・行数 期待1/1/1 実測%d/%d/%d 番号=%d", depth, state, count, r03LiveNumber(err))
		}
	}
	checkLock()
	body, err := executeSQLAPIInExecution(ctx, "nowait", []string{l.files.nowait}, map[string]any{"id": id}, nil)
	if len(body) != 0 || r03LiveNumber(err) != 1222 {
		t.Fatalf("D01 末尾SELECTのNOWAIT対照 期待1222/本文0 実測%d/%d", r03LiveNumber(err), len(body))
	}
	t.Log("D01 Aの未確定行1件、末尾SELECTはNOWAITでロック競合1222")
	return sync.OnceFunc(func() { checkLock(); unlock() })
}

func disconnectPool(t *testing.T, cfg Config) (*disconnectConnector, *sql.DB) {
	t.Helper()
	p, err := sqlServerParams(cfg)
	if err != nil || p.Host != "127.0.0.1" || p.TLSConfig == nil || p.TLSConfig.InsecureSkipVerify || p.DisableRetry {
		t.Fatal("試験用TCP・証明書検証・固定ドライバの再試行設定が不正")
	}
	c := &disconnectConnector{r03LiveConnector: r03LiveConnector{&sqlServerConnector{p, 8 * time.Second}}}
	pool := sql.OpenDB(c)
	configureDBPool(pool, cfg)
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { pool.Close(); db, dbType = oldDB, oldType })
	resetJavascriptInclude(t)
	return c, pool
}
func TestR03LiveDisconnect(t *testing.T) {
	path, explicit := os.LookupEnv("NYANQL_SQLSERVER_DISCONNECT_CONFIG")
	if !explicit {
		t.Skip("専用SQL Serverの通信断試験は端末から明示実行")
	}
	cfg := loadSQLServerTestConfig(t, path)
	c, pool := disconnectPool(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	a, err := pool.Conn(ctx)
	if err != nil {
		t.Fatalf("Aの取得失敗 %v", safeSQLServerError(err))
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error("Aの返却失敗")
		}
		r03LiveInUse(t, pool, 0)
	}()
	var observer int64
	var version, edition string
	var level int
	const identity = `SELECT @@SPID, CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)),compatibility_level FROM sys.databases WHERE name=DB_NAME() AND name=@p1 AND ORIGINAL_LOGIN()=@p2`
	if err := a.QueryRowContext(ctx, identity, cfg.DBName, cfg.DBUsername).Scan(&observer, &version, &edition, &level); err != nil || observer <= 0 {
		t.Fatalf("専用DB・ログインの照合失敗 番号=%d", r03LiveNumber(err))
	}
	t.Logf("AのSPID=%d SQL Server %s %s 互換性=%d 最大接続=%d", observer, version, edition, level, pool.Stats().MaxOpenConnections)
	if _, err := a.ExecContext(ctx, "SET IMPLICIT_TRANSACTIONS OFF; SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		t.Fatal("Aの自動コミットと分離レベルの設定失敗")
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	name := "##nyanql_disconnect_" + hex.EncodeToString(nonce[:])
	table := "[" + name + "]"
	if _, err := a.ExecContext(ctx, "CREATE TABLE "+table+" (row_id INT IDENTITY PRIMARY KEY, request_id INT NOT NULL, item_value INT NOT NULL)"); err != nil {
		t.Fatalf("今回の一時表のCREATE失敗 番号=%d", r03LiveNumber(err))
	}
	defer func() {
		clean, end := context.WithTimeout(context.Background(), 8*time.Second)
		defer end()
		if _, err := a.ExecContext(clean, "DROP TABLE "+table); err != nil {
			t.Errorf("今回の一時表のDROP失敗 番号=%d", r03LiveNumber(err))
			return
		}
		var n int
		if err := a.QueryRowContext(clean, "SELECT CASE WHEN OBJECT_ID(N'tempdb..'+@p1,N'U') IS NULL THEN 0 ELSE 1 END", name).Scan(&n); err != nil || n != 0 {
			t.Errorf("一時表のDROP後 期待0 実測%d 番号=%d", n, r03LiveNumber(err))
			return
		}
		t.Log("今回作成した一時表のDROP成功、存在件数0")
	}()
	l := disconnectLab{connector: c, files: disconnectSQLFiles(t, table), table: table, observer: observer}
	l.values = func(ctx context.Context, id int64) ([]int64, error) { return disconnectValues(ctx, a, table, id) }
	l.lock = func(t *testing.T, ctx context.Context, id int64) func() { return disconnectLock(t, ctx, a, &l, id) }
	l.cases(t)
}

// 固定ドライバのTLS・TDS補助試験。合成SQLに限って受け、サーバー側で受けた
// INSERTをTx別に保留する。実DBの確定状態とは分けて検証する。
type disconnectPeer struct {
	mu        sync.Mutex
	committed map[int64][]int64
}

func (p *disconnectPeer) save(rows []r07Row) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, row := range rows {
		p.committed[row[0]] = append(p.committed[row[0]], row[1])
	}
}
func (p *disconnectPeer) values(_ context.Context, id int64) ([]int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.committed[id]...), nil
}

// 試験RPCのBIGINT引数に固定した型・長さを照合する。受信内容は保存しない。
func disconnectPeerInt(data []byte, name string) (int64, bool) {
	field := append([]byte{byte(len(name))}, sqlServerTestWide(name)...)
	field = append(field, 0, 0x26, 8, 8)
	i := bytes.LastIndex(data, field)
	if i < 0 || len(data)-i-len(field) < 8 {
		return 0, false
	}
	return int64(binary.LittleEndian.Uint64(data[i+len(field):])), true
}
func (p *disconnectPeer) serve(c net.Conn, gen int) error {
	var pending []r07Row
	active := false
	for {
		kind, data, err := readSQLServerTestPacket(c)
		if err != nil {
			return err
		}
		done := make([]byte, 13)
		done[0] = 0xfd
		var reply []byte
		switch kind {
		case 1:
			switch {
			case bytes.Contains(data, sqlServerTestWide(r03LiveSessionSQL)):
				reply = sqlServerTestIntRow([]string{"spid"}, uint32(50+gen))
			case bytes.Contains(data, sqlServerTestWide(r03LiveHealth)):
				reply = sqlServerTestIntRow([]string{"test_value", "transaction_count", "transaction_state"}, 1, 0, 0)
			case bytes.Contains(data, sqlServerTestWide("select 1;")): // 固定ドライバのPing
			default:
				return errors.New("補助試験で想定外のSQLバッチ")
			}
		case 14:
			op, env, err := sqlServerTestTxReply(gen, data)
			if err != nil {
				return err
			}
			if op == "Commit" {
				p.save(pending)
			}
			pending = nil
			active = op == "Begin"
			reply = env
		case 3:
			id, ok := disconnectPeerInt(data, "@p1")
			if !ok {
				return errors.New("模擬RPCの論理IDが不正")
			}
			switch {
			case bytes.Contains(data, sqlServerTestWide("UNION ALL")):
				reply = sqlServerTestIntRow([]string{"marker", "session_id"}, 1, uint32(50+gen))
				// メッセージ終端を付けず、残りの行とDONEを保持したまま切断を待つ。
				h := []byte{4, 0, 0, 0, 0, 0, 1, 0}
				binary.BigEndian.PutUint16(h[2:], uint16(8+len(reply)))
				if _, err := c.Write(append(h, reply...)); err != nil {
					return err
				}
				continue
			case bytes.Contains(data, sqlServerTestWide("SELECT item_value, @@TRANCOUNT")):
				if !active || len(pending) != 1 || pending[0][0] != id {
					return errors.New("模擬Txの未確定行が不一致")
				}
				reply = sqlServerTestIntRow([]string{"item_value", "depth"}, uint32(pending[0][1]), 1)
			case bytes.Contains(data, sqlServerTestWide("INSERT INTO")):
				v, ok := disconnectPeerInt(data, "@p2")
				if !ok {
					return errors.New("模擬RPCの値が不正")
				}
				row := r07Row{id, v}
				if active {
					pending = append(pending, row)
				} else {
					p.save([]r07Row{row})
				}
				if bytes.Contains(data, sqlServerTestWide("OUTPUT INSERTED.item_value")) {
					reply = sqlServerTestIntRow([]string{"item_value"}, uint32(v))
				}
				done[1] = 0x10
				done[5] = 1
			default:
				return errors.New("補助試験で想定外のRPC")
			}
		default:
			return errors.New("補助試験で想定外の要求")
		}
		if active {
			done[1] |= 4
		}
		if err := writeSQLServerTestPacket(c, 4, append(reply, done...)); err != nil {
			return err
		}
	}
}
func TestR03DisconnectFixedDriver(t *testing.T) {
	listener, cfg := startSQLServerTestListener(t)
	cert, ca := sqlServerTestCertificates(t, false)
	cfg.DBCAFile = ca
	cfg.MaxOpenConnections, cfg.MaxIdleConnections = 2, 2
	peer := &disconnectPeer{committed: make(map[int64][]int64)}
	var workers sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for gen := 1; ; gen++ {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				err := serveSQLServerTestSession(raw, cert, "", nil, func(c net.Conn) error { return peer.serve(c, gen) })
				var network net.Error
				if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !(errors.As(err, &network) && !network.Timeout()) {
					t.Errorf("模擬TLSセッション%dの処理失敗 種別=%T", gen, err)
				}
			}()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-acceptDone; workers.Wait() })
	c, pool := disconnectPool(t, cfg)
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	a, err := pool.Conn(ctx)
	if err != nil {
		t.Fatalf("模擬Aの取得失敗 %v", safeSQLServerError(err))
	}
	defer func() { a.Close(); r03LiveInUse(t, pool, 0) }()
	table := "[##nyanql_disconnect_fixture]"
	l := disconnectLab{connector: c, files: disconnectSQLFiles(t, table), table: table, observer: 51, values: peer.values}
	l.cases(t)
	if t.Failed() {
		return
	}
	t.Run("送信前の再取得", func(t *testing.T) {
		// アイドル中にローカルソケットを閉じ、最初のExecの送信が確実に失敗する対照。
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		old := l.active
		if err := old.socket.Conn.Close(); err != nil {
			t.Fatal("送信前にBを閉じられません")
		}
		before := c.opened.Load()
		r := &disconnectRun{ctx: ctx, target: old}
		params := map[string]any{"id": int64(701), "v1": int64(11)}
		body, err := executeSQLAPIInExecution(context.WithValue(ctx, disconnectKey{}, r), "retry", []string{l.files.one}, params, nil)
		var result map[string]any
		got, _ := peer.values(ctx, 701)
		if err != nil || !r03LiveResult(body, &result) || result == nil || len(result) != 0 || !reflect.DeepEqual(got, []int64{11}) {
			t.Fatalf("送信前の再取得後の更新応答、保存値を照合できません 値=%v エラー種別=%T", got, err)
		}
		calls := r.calls
		if len(calls) != 2 || calls[0].op != "Exec" || !calls[0].retryable || calls[0].ok || calls[0].gen != old.generation ||
			calls[1].op != "Exec" || !calls[1].ok || calls[1].gen <= old.generation || c.opened.Load() != before+1 {
			t.Fatalf("送信前の失敗から1回の再取得・再試行を期待 Exec等の試行数=%d 新規接続数=%d", len(calls), c.opened.Load()-before)
		}
		r03LiveInUse(t, pool, 1)
	})
	t.Run("Bの接続前取消し", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		before := c.opened.Load()
		conn, err := c.Connect(ctx)
		if conn != nil || err == nil || c.opened.Load() != before {
			t.Fatal("取消し済みの接続取得を失敗として記録できません")
		}
	})
}

func TestR08SQLServerSchemaParameters(t *testing.T) {
	old := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = old })
	params := map[string]any{"v": "abc"}
	arg := []any{"abc"}
	for _, tc := range []struct {
		name, source, query string
		args                []any
		columns             []string
	}{
		{"A", `SELECT /*v*/"sample";`, "SELECT @p1;", arg, nil},
		{"B", `SELECT /*v*/"other";`, "SELECT @p1;", arg, nil},
		{"C", `SELECT /*v*/'sample';`, "SELECT @p1;", arg, nil},
		{"D", `SELECT /*v*/"sample" AS actual;`, "SELECT @p1 AS actual;", arg, []string{"actual"}},
		{"E", `SELECT "sample" FROM (SELECT 1 AS "sample") AS t;`, `SELECT "sample" FROM (SELECT 1 AS "sample") AS t;`, nil, []string{"sample"}},
		{"true", "SELECT /*v*/true;", "SELECT @p1;", arg, nil},
		{"false", "SELECT /*v*/false;", "SELECT @p1;", arg, nil},
		{"配列形式のテスト値", "SELECT /*v*/[1,2];", "SELECT @p1;", arg, nil},
		{"識別子と入れ子コメント", `SELECT "a""/*v*/b", [x]]y], '/*v*/true' AS s /* outer /*v*/"test" */;`, `SELECT "a""/*v*/b", [x]]y], '/*v*/true' AS s /* outer /*v*/"test" */;`, nil, []string{`a"/*v*/b`, "x]y", "s"}},
		{"一部の列だけ不明", `SELECT t.id, /*v*/"test" FROM t;`, "SELECT t.id, @p1 FROM t;", arg, nil},
		{"CTEと別名", `WITH c AS (SELECT /*v*/"test" AS n) SELECT c.n AS [actual] FROM c;`, "WITH c AS (SELECT @p1 AS n) SELECT c.n AS [actual] FROM c;", arg, []string{"actual"}},
		{"直接OUTPUT", `DELETE FROM t OUTPUT deleted.id, /*v*/"test";`, "DELETE FROM t OUTPUT deleted.id, @p1;", arg, nil},
		{"直接OUTPUTの別名", `DELETE FROM t OUTPUT deleted.id, /*v*/true AS actual;`, "DELETE FROM t OUTPUT deleted.id, @p1 AS actual;", arg, []string{"id", "actual"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, args, rows, err := prepareSQLExecution(tc.source, params)
			if err != nil || !rows || q != tc.query || !reflect.DeepEqual(args, tc.args) {
				t.Fatalf("実行SQL=%q 引数=%#v Query=%t err=%v", q, args, rows, err)
			}
			got := generateSQLOutputSchemaFromSource(tc.source)
			if !reflect.DeepEqual(got, sqlResultSetOutputSchema(tc.columns, tc.columns != nil)) {
				t.Errorf("期待列=%v 公開スキーマ=%v", tc.columns, got)
			}
		})
	}
}

func TestR08SQLServerConditionalSchema(t *testing.T) {
	old := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = old })
	for _, tc := range []struct {
		source string
		want   map[string]any
	}{
		{`SELECT id /*BEGIN*//*IF flag != null*/, /*v*/"test" AS n /*END*//*END*/ FROM t`, sqlResultSetOutputSchema(nil, false)},
		{`UPDATE t SET n=/*v*/"test" /*IF flag != null*/ OUTPUT inserted.n /*END*/`, sqlResponseOutputSchema(map[string]any{})},
		{`UPDATE t SET n=/*v*/"test" OUTPUT inserted.n INTO #saved`, sqlMutationOutputSchema()},
	} {
		if got := generateSQLOutputSchemaFromSource(tc.source); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("条件・OUTPUTのスキーマ %q: %v", tc.source, got)
		}
	}
	// 全分岐を合算すると上限を超える。静的解析は条件を保存し、実行上限を課さない。
	condition := " /*IF flag != null*/ AND v IN (" + strings.Repeat("/*v*/1,", sqlServerParameterLimit-1) + "/*v*/1) /*END*/"
	source := "SELECT /*v*/true AS actual FROM t WHERE 1=1" + condition
	if got := generateSQLOutputSchemaFromSource(source); !reflect.DeepEqual(got, sqlResultSetOutputSchema([]string{"actual"}, true)) {
		t.Fatalf("条件内の引数数で列名を失いました: %v", got)
	}
	for _, active := range []bool{false, true} {
		p := map[string]any{"v": "abc"}
		if active {
			p["flag"] = true
		}
		q, args, rows, err := prepareSQLExecution(processConditionals(source, p), p)
		if active {
			if err == nil || q != "" || len(args) != 0 {
				t.Fatal("実行時の上限超過を拒否できません")
			}
		} else if err != nil || !rows || !reflect.DeepEqual(args, []any{"abc"}) {
			t.Fatalf("条件除外後の実行SQL=%q 引数=%v err=%v", q, args, err)
		}
	}
}

func TestR08PublishedOutputSchema(t *testing.T) {
	// 設定検証を省いた内部関数の試験。登録可能な構成はTestR08LoadedMCPToolsで検証する。
	// 「計測列」はこのドライバが与える名前。SQL Serverでの無名式の列名はT12で観測する。
	c := &r06Connector{columns: []string{"計測列"}, meta: []r06Meta{{name: "NVARCHAR"}}, row: []driver.Value{"abc"}}
	r08UseProbe(t, c)
	dir := t.TempDir()
	first, last := filepath.Join(dir, "first.sql"), filepath.Join(dir, "last.sql")
	writeTestFile(t, first, "SELECT 1 AS first;")
	writeTestFile(t, last, `SELECT /*v*/"sample";`)
	api := APIConfig{SQL: []string{first, last}}
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"op": api}, filepath.Join(dir, "api.json"), [32]byte{})
	detail := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(snapshot, detail, httptest.NewRequest("GET", "/nyan/op", nil))
	if detail.Code != http.StatusOK {
		t.Fatalf("API詳細=%d %s", detail.Code, detail.Body.String())
	}
	detailSchema := decodeTestJSONObject(t, detail.Body.Bytes())["outputSchema"].(map[string]any)
	server := APIConfig{Tools: []MCPToolConfig{{API: "op"}}}
	list := performTestMCPRequest(t, snapshot, server, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "")
	if list.Code != http.StatusOK {
		t.Fatalf("MCP tools/list=%d %s", list.Code, list.Body.String())
	}
	tool := decodeTestJSONObject(t, list.Body.Bytes())["result"].(map[string]any)["tools"].([]any)[0].(map[string]any)
	toolSchema := tool["outputSchema"].(map[string]any)
	if !reflect.DeepEqual(detailSchema, toolSchema) {
		t.Fatal("API詳細とMCPツール定義が不一致")
	}
	call := performTestMCPRequest(t, snapshot, server, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"op","arguments":{"v":"abc"}}}`, "")
	if call.Code != http.StatusOK {
		t.Fatalf("MCP tools/call=%d %s", call.Code, call.Body.String())
	}
	result := decodeTestJSONObject(t, call.Body.Bytes())["result"].(map[string]any)
	body := result["structuredContent"]
	want := map[string]any{"success": true, "status": float64(200), "result": []any{map[string]any{"計測列": "abc"}}}
	if !reflect.DeepEqual(body, want) || c.calls != 2 || c.execCalls != 0 || c.query != "SELECT @p1;" || !reflect.DeepEqual(c.args, []driver.NamedValue{{Ordinal: 1, Value: "abc"}}) {
		t.Fatalf("応答=%v Query=%d Exec=%d SQL=%q 引数=%v", result, c.calls, c.execCalls, c.query, c.args)
	}
	if err := validateJSONSchemaValue(toolSchema, body); err != nil {
		t.Errorf("公開スキーマと計測結果が不一致: %v", err)
	}
	// 列名だけを未確定にし、SQL応答と行配列の制約は公開する。
	if err := validateJSONSchemaValue(detailSchema, map[string]any{"success": true, "status": float64(200), "result": "abc"}); err == nil {
		t.Error("行配列でない結果を公開スキーマが許容しました")
	}

	out := filepath.Join(dir, "out.js")
	writeTestFile(t, out, `const nyanOutputSchema = {type:"object", title:"explicit"};`)
	api.OutCheck = out
	resolved, err := resolveAPISchema(api)
	if err != nil || resolved.OutputSource != schemaSourceOutCheck || resolved.Output["title"] != "explicit" {
		t.Fatalf("明示スキーマが優先されません: %v %v", resolved, err)
	}
}

func r08UseProbe(t *testing.T, c *r06Connector) {
	t.Helper()
	pool := sql.OpenDB(c)
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() { db, dbType = oldDB, oldType; pool.Close() })
}

func TestR08LoadedSQLAPI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api.json")
	writeTestFile(t, filepath.Join(dir, "first.sql"), "UPDATE saved SET n=n+1;")
	writeTestFile(t, filepath.Join(dir, "tool.js"), "({ok:true})")
	for _, tc := range []struct{ target, reason string }{
		{`{"sql":["first.sql"]}`, "invalid backing API"},
		{`{"script":"tool.js","sql":["first.sql"]}`, "if script is set, sql cannot be specified"},
		{`{"script":"missing.js"}`, "script must be a regular file"},
	} {
		writeTestFile(t, path, `{"op":`+tc.target+`,"local":{"type":"mcp","transport":"stdio","tools":["op"]}}`)
		if _, err := loadAPIConfigFile(path); err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Fatalf("設定 %s の拒否理由=%v", tc.target, err)
		}
	}
	c := &r06Connector{meta: []r06Meta{{name: "NVARCHAR"}}, row: []driver.Value{"abc"}}
	r08UseProbe(t, c)
	if _, err := db.Exec("CREATE TABLE saved(n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, `{"op":{"sql":["first.sql","last.sql"]}}`)
	for _, tc := range []struct {
		source, bound, column string
		known                 bool
	}{
		{`SELECT /*v*/"sample";`, "SELECT @p1;", "計測列", false},
		{`SELECT /*v*/"sample" AS actual;`, "SELECT @p1 AS actual;", "actual", true},
		{`SELECT UPPER(/*v*/'x');`, "SELECT UPPER(@p1);", "計測列", false},
	} {
		writeTestFile(t, filepath.Join(dir, "last.sql"), tc.source)
		c.columns = []string{tc.column}
		loaded, err := loadAPIConfigFile(path)
		if err != nil {
			t.Fatal(err)
		}
		detail := httptest.NewRecorder()
		handleNyanDetailWithSnapshot(loaded.Snapshot, detail, httptest.NewRequest("GET", "/nyan/op", nil))
		if detail.Code != 200 {
			t.Fatal(detail.Body.String())
		}
		schema := decodeTestJSONObject(t, detail.Body.Bytes())["outputSchema"].(map[string]any)
		wantSchema, err := json.Marshal(sqlResultSetOutputSchema(c.columns, tc.known))
		if err != nil || !reflect.DeepEqual(schema, decodeTestJSONObject(t, wantSchema)) {
			t.Fatalf("最終SQL %q の公開スキーマ=%v", tc.source, schema)
		}
		req := httptest.NewRequest("POST", "/op", strings.NewReader(`{"v":"abc"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		queries, execs := c.calls, c.execCalls
		handleRequestWithSnapshot(loaded.Snapshot, rec, req)
		body := decodeTestJSONObject(t, rec.Body.Bytes())
		want := map[string]any{"success": true, "status": float64(200), "result": []any{map[string]any{tc.column: "abc"}}}
		if rec.Code != 200 || !reflect.DeepEqual(body, want) || validateJSONSchemaValue(schema, body) != nil || c.calls-queries != 1 || c.execCalls-execs != 1 || c.query != tc.bound || !reflect.DeepEqual(c.args, []driver.NamedValue{{Ordinal: 1, Value: "abc"}}) {
			t.Fatalf("%q のHTTP応答=%v Query=%d Exec=%d 最終SQL=%q 引数=%v", tc.source, body, c.calls-queries, c.execCalls-execs, c.query, c.args)
		}
	}
}

// 実際に読み込んだサーバーを使い、stdioは同じセッションで初期化から後続要求まで処理する。
func r08MCPClient(t *testing.T, snapshot *APIConfigSnapshot, name string) func(string) map[string]any {
	t.Helper()
	server := snapshot.Definitions[name]
	if server.Transport == "stdio" {
		client, serverIO := net.Pipe()
		if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			err := serveMCPStdio(serverIO, serverIO, snapshot, name, server)
			serverIO.Close()
			done <- err
		}()
		t.Cleanup(func() {
			client.Close()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
		decoder := json.NewDecoder(client)
		send := func(body string) map[string]any {
			t.Helper()
			if _, err := fmt.Fprintln(client, body); err != nil {
				t.Fatal(err)
			}
			var response map[string]any
			if err := decoder.Decode(&response); err != nil {
				t.Fatal(err)
			}
			return response["result"].(map[string]any)
		}
		init := send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"r08","version":"1"}}}`)
		if init["protocolVersion"] != mcpProtocolVersion20251125 {
			t.Fatal(init)
		}
		if _, err := fmt.Fprintln(client, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
			t.Fatal(err)
		}
		return send
	}
	return func(body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest("POST", "/"+name, strings.NewReader(body))
		req.Header.Set("Origin", "https://client.example")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
		rec := httptest.NewRecorder()
		handleMCPRequestWithSnapshot(snapshot, rec, req, name, server)
		if rec.Code != 200 {
			t.Fatalf("MCP HTTP=%d %s", rec.Code, rec.Body.String())
		}
		return decodeTestJSONObject(t, rec.Body.Bytes())["result"].(map[string]any)
	}
}

func TestR08LoadedMCPTools(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	c := &r06Connector{sqlitePath: filepath.Join(dir, "saved.db"), columns: []string{"id", "amount"}, meta: []r06Meta{{name: "BIGINT"}, {"DECIMAL", 38, 18, true}}, row: []driver.Value{int64(math.MaxInt64), []byte(r06WideDecimal)}}
	r08UseProbe(t, c)
	reader, err := sql.Open("sqlite3", c.sqlitePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	if _, err := reader.Exec("CREATE TABLE saved(n INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	for file, src := range map[string]string{
		"api.json": `{
			"precise":{"script":"precise.js","paramCheck":"input.js","outCheck":"output.js"},
			"operation":{"script":"operation.js"},
			"http_mcp":{"type":"mcp","transport":"streamable_http","allowedOrigins":["https://client.example"],"tools":["precise","operation"]},
			"local_mcp":{"type":"mcp","transport":"stdio","tools":["precise","operation"]}}`,
		"input.js":    `const nyanInputSchema={type:"object",properties:{id:{type:"string"},amount:{type:"string"}},required:["id","amount"],additionalProperties:false}; ({success:true,status:200});`,
		"output.js":   `const nyanOutputSchema={type:"object",properties:{values:{type:"array",items:{type:"object",properties:{id:{type:"string"},amount:{type:"string"}},required:["id","amount"]}}},required:["values"]}; ({success:true,status:200});`,
		"precise.js":  `const nyanAcceptedParams={legacy:0}; ({values:nyanRunSQL("./precise.sql",{id:nyanAllParams.id,amount:nyanAllParams.amount})});`,
		"precise.sql": `SELECT CAST(/*id*/'0' AS BIGINT) AS id, CAST(/*amount*/'0' AS DECIMAL(38,18)) AS amount;`,
		"save.sql":    `INSERT INTO saved(n) VALUES (/*n*/0);`,
		"output.sql":  `UPDATE items SET n=1 OUTPUT inserted.id, inserted.amount;`,
		"limit.sql":   `SELECT id, amount FROM items WHERE id IN (/*ids*/1);`,
		"failure.sql": `INSERT INTO r08_private_missing(n) VALUES (1);`,
		"operation.js": `const nyanAcceptedParams={op:"",n:0};
			let value;
			switch(nyanAllParams.op) {
			case "save": value=nyanRunSQL("./save.sql",{n:nyanAllParams.n}); break;
			case "output": value=nyanRunSQL("./output.sql"); break;
			case "limit": value=nyanRunSQL("./limit.sql",{ids:Array(nyanAllParams.n).fill(1)}); break;
			case "caught":
				nyanRunSQL("./save.sql",{n:nyanAllParams.n});
				try {nyanRunSQL("./failure.sql")} catch(e) {value="caught"}
				break;
			}
			({value:value});`,
	} {
		writeTestFile(t, filepath.Join(dir, file), src)
	}
	loaded, err := loadAPIConfigFile(filepath.Join(dir, "api.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"http_mcp", "local_mcp"} {
		t.Run(name, func(t *testing.T) {
			send := r08MCPClient(t, loaded.Snapshot, name)
			list := send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)["tools"].([]any)
			if len(list) != 2 {
				t.Fatal(list)
			}
			tools := map[string]map[string]any{}
			for _, entry := range list {
				tool := entry.(map[string]any)
				tools[tool["name"].(string)] = tool
			}
			input := tools["precise"]["inputSchema"].(map[string]any)
			args := map[string]any{"id": "9223372036854775807", "amount": r06WideDecimal}
			legacy := tools["operation"]["inputSchema"].(map[string]any)
			if _, present := tools["operation"]["outputSchema"]; present || validateJSONSchemaValue(input, args) != nil || validateJSONSchemaValue(input, map[string]any{"legacy": 0}) == nil || legacy["properties"].(map[string]any)["op"] == nil {
				t.Fatalf("ツール定義=%v", list)
			}
			call := func(tool string, args map[string]any) map[string]any {
				t.Helper()
				b, err := json.Marshal(map[string]any{"name": tool, "arguments": args})
				if err != nil {
					t.Fatal(err)
				}
				return send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":` + string(b) + "}")
			}
			success := func(result map[string]any, want map[string]any) {
				t.Helper()
				body := result["structuredContent"]
				txt := result["content"].([]any)[0].(map[string]any)["text"].(string)
				if result["isError"] == true || !reflect.DeepEqual(body, want) || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(txt)), body) {
					t.Fatalf("ツール応答=%v 期待=%v", result, want)
				}
			}
			rows := []any{map[string]any{"id": args["id"], "amount": args["amount"]}}
			precise := func() {
				t.Helper()
				before := c.calls
				res := call("precise", args)
				success(res, map[string]any{"values": rows})
				schema := tools["precise"]["outputSchema"].(map[string]any)
				if err := validateJSONSchemaValue(schema, res["structuredContent"]); err != nil || validateJSONSchemaValue(schema, map[string]any{"result": rows}) == nil {
					t.Fatalf("JSの応答と出力スキーマ %v %v", schema, err)
				}
				if c.calls != before+1 || c.query != "SELECT CAST(@p1 AS BIGINT) AS id, CAST(@p2 AS DECIMAL(38,18)) AS amount;" || !reflect.DeepEqual(c.args, []driver.NamedValue{{Ordinal: 1, Value: args["id"]}, {Ordinal: 2, Value: args["amount"]}}) {
					t.Fatalf("精密文字列のバインド %q %v", c.query, c.args)
				}
			}
			precise()
			key := 10*i + 1
			op := func(op string, n int) map[string]any { return call("operation", map[string]any{"op": op, "n": n}) }
			queries, execs := c.calls, c.execCalls
			success(op("save", key), map[string]any{"value": map[string]any{"rowsAffected": float64(1)}})
			success(op("output", 0), map[string]any{"value": rows})
			if c.calls != queries+1 || c.execCalls != execs+1 || c.query != "UPDATE items SET n=1 OUTPUT inserted.id, inserted.amount;" {
				t.Fatal("通常更新と直接OUTPUTの呼出しが不一致")
			}
			success(op("limit", 1), map[string]any{"value": rows})
			if c.query != "SELECT id, amount FROM items WHERE id IN (@p1);" || len(c.args) != 1 {
				t.Fatal("上限未満の対照SQLが不一致")
			}
			for _, failure := range []string{"limit", "caught"} {
				queries, execs = c.calls, c.execCalls
				n := key + 1
				if failure == "limit" {
					n = 2099
				}
				res := op(failure, n)
				if res["isError"] != true || res["structuredContent"] != nil || res["content"].([]any)[0].(map[string]any)["text"] != "Tool execution failed" {
					t.Fatalf("%s のエラー応答=%v", failure, res)
				}
				wantExec := 0
				if failure == "caught" {
					wantExec = 2
				}
				if c.calls != queries || c.execCalls-execs != wantExec {
					t.Fatalf("%s Query=%d Exec=%d", failure, c.calls-queries, c.execCalls-execs)
				}
				precise()
			}
			var kept, rolledBack int
			err := reader.QueryRow("SELECT count(CASE WHEN n=? THEN 1 END),count(CASE WHEN n=? THEN 1 END) FROM saved", key, key+1).Scan(&kept, &rolledBack)
			if err != nil || kept != 1 || rolledBack != 0 {
				t.Fatalf("別接続の確定行 正常=%d 例外捕捉=%d err=%v", kept, rolledBack, err)
			}
		})
	}
}

func TestR08ConditionalParameterBoundary(t *testing.T) {
	old := dbType
	dbType = "sqlserver"
	t.Cleanup(func() { dbType = old })
	const from = "\nFROM (SELECT 1 AS sample, 2 AS other) AS t;"
	for _, name := range []string{"sample", "other"} {
		source := `SELECT /*IF v != null*//*v*//*END*/"` + name + `"` + from
		for _, tc := range []struct {
			input  string
			params map[string]any
			expr   string
			args   []any
		}{
			{"文字列", map[string]any{"v": "abc"}, "@p1", []any{"abc"}},
			{"省略", map[string]any{}, `"` + name + `"`, nil},
			{"null", map[string]any{"v": nil}, `"` + name + `"`, nil},
		} {
			t.Run(name+"/"+tc.input, func(t *testing.T) {
				expanded := processConditionals(processWhereBlock(source, tc.params), tc.params)
				query, args, rows, err := prepareSQLExecution(expanded, tc.params)
				if query != "SELECT "+tc.expr+from || !reflect.DeepEqual(args, tc.args) || !rows || err != nil {
					t.Fatalf("実行SQL=%q 引数=%#v Query=%t err=%v", query, args, rows, err)
				}
				got := generateSQLOutputSchemaFromSource(source)
				if !reflect.DeepEqual(got, sqlResultSetOutputSchema(nil, false)) {
					t.Errorf("元テンプレートの公開スキーマ=%v 実行SQL=%q 引数=%v", got, query, args)
				}
			})
		}
	}
	for _, tc := range []struct{ source, column string }{
		{`SELECT /*IF v != null*//*v*//*END*/"sample" AS actual FROM t`, "actual"},
		{`SELECT "sample" FROM t /*IF v != null*/ WHERE n=/*v*/'test' /*END*/`, "sample"},
		{`SELECT "sample" /*IF v != null*/, /*v*/'test' AS extra /*END*/ FROM t`, ""},
		{`SELECT /*IF v != null*//*v*//*END*/[sample] FROM t`, ""},
		{`SELECT /*IF v != null*//*v*//*END*/sample FROM t`, "sample"},
		{`SELECT /*v*//*IF flag != null*/-- 説明
/*END*/"sample" FROM t`, ""},
		{`SELECT /*IF flag != null*//*v*/-- 常にパラメータと識別子を隔てる
/*END*/"sample" FROM t`, "sample"},
	} {
		var cols []string
		if tc.column != "" {
			cols = []string{tc.column}
		}
		if got := generateSQLOutputSchemaFromSource(tc.source); !reflect.DeepEqual(got, sqlResultSetOutputSchema(cols, cols != nil)) {
			t.Errorf("列の確定範囲 %q: %v", tc.source, got)
		}
	}
}

// T06の実資材を設定から読み、SQL Serverの実行方式をドライバ境界で記録する。
type t06Case struct {
	Step, Op      string
	Args, Columns []string
	Rows          []map[string]any
	Affected      *int64
	Error         bool
}

type t06Connector struct {
	r05Connector
	columns   []string
	rows      [][]driver.Value
	args      []driver.NamedValue
	statement string
	delivered int
}

func (p *t06Connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := p.r05Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &t06Conn{conn.(*r05Conn), p}, nil
}

type t06Conn struct {
	*r05Conn
	p *t06Connector
}

func (c *t06Conn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.p.statement, c.p.args = q, append([]driver.NamedValue(nil), args...)
	return c.r05Conn.ExecContext(ctx, q, args)
}

func (c *t06Conn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	p := c.p
	p.statement, p.args = q, append([]driver.NamedValue(nil), args...)
	p.calls = append(p.calls, "Query")
	if p.failure == "constraint" {
		return nil, errors.New("合成制約違反")
	}
	if p.failure != "" {
		return &t06FaultRows{&r05Rows{ctx: ctx, query: q, r: &p.r05Connector}, p}, nil
	}
	meta := make([]r06Meta, len(p.columns))
	for i, col := range p.columns {
		meta[i].name = "NVARCHAR"
		if col == "id" || col == "marker" {
			meta[i].name = "INT"
		}
	}
	return &r06Rows{probe: &r06Connector{columns: p.columns, meta: meta}, rows: p.rows}, nil
}

// 有効なT06の先頭行を読み出した後に、R05の末尾・Close・追加セット異常を注入する。
type t06FaultRows struct {
	*r05Rows
	p *t06Connector
}

func (r *t06FaultRows) Columns() []string { return []string{"id", "code", "label"} }
func (r *t06FaultRows) Next(dst []driver.Value) error {
	if r.sent == 0 {
		copy(dst, []driver.Value{int64(51), "K1", "山田"})
		r.sent++
		r.p.delivered++
		return nil
	}
	return r.r05Rows.Next(dst)
}

func TestT06LoadedOutput(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	assets := filepath.Join("tools", "sqlserver-t06")
	read := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(assets, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	var cases []t06Case
	if err := json.Unmarshal([]byte(read("expected.json")), &cases); err != nil || len(cases) != 15 {
		t.Fatal("固定期待値", err)
	}
	templates := map[string]string{}
	for _, tc := range cases {
		src := strings.NewReplacer("[T06_ITEMS]", "[##nyanql_t06_test_items]", "[T06_AUDIT]", "[##nyanql_t06_test_audit]").Replace(read("sql/" + tc.Op + ".sql"))
		writeTestFile(t, filepath.Join(dir, tc.Op+".sql"), src)
		templates[tc.Op] = src
	}
	for _, name := range []string{"api.json", "cases.js"} {
		writeTestFile(t, filepath.Join(dir, name), read(name))
	}
	p := &t06Connector{r05Connector: r05Connector{path: filepath.Join(dir, "local.db")}}
	oldDB, oldType := db, dbType
	db = sql.OpenDB(p)
	db.SetMaxOpenConns(1)
	dbType = "sqlserver"
	t.Cleanup(func() { db.Close(); db, dbType = oldDB, oldType })
	cfg, err := loadAPIConfigFile(filepath.Join(dir, "api.json"))
	if err != nil {
		t.Fatal(err)
	}
	send := r08MCPClient(t, cfg.Snapshot, "t06")
	tools := send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)["tools"].([]any)
	if len(tools) != 1 {
		t.Fatal("ツール数")
	}
	tool := tools[0].(map[string]any)
	if tool["name"] != "mutation" || tool["inputSchema"].(map[string]any)["type"] != "object" {
		t.Fatal(tool)
	}
	if _, ok := tool["outputSchema"]; ok {
		t.Fatal("JSツールの出力スキーマ")
	}
	// Go計測用の非連続ID。配布候補ではすべて観測器から取得する。
	ids := map[string]int64{"K1": 51, "K2": 17, "K3": 93}
	placeholder := regexp.MustCompile(`/\*(key2?|label2?)\*/'[^']*'`)
	errorBody := map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Tool execution failed"}}}
	for _, route := range []string{"a", "b"} {
		for _, tc := range cases {
			t.Run(route+"/"+tc.Step, func(t *testing.T) {
				p.calls, p.args, p.affected, p.rows, p.failure = nil, nil, 0, nil, ""
				p.columns = tc.Columns
				var expected []any
				for _, row := range tc.Rows {
					m := map[string]any{"id": float64(ids[row["code"].(string)])}
					for k, v := range row {
						m[k] = v
					}
					values := make([]driver.Value, len(tc.Columns))
					for i, col := range tc.Columns {
						values[i] = m[col]
						if n, ok := values[i].(float64); ok {
							values[i] = int64(n)
						}
					}
					p.rows = append([][]driver.Value{values}, p.rows...)
					expected = append([]any{m}, expected...)
				}
				method := "Query"
				wantSchema := sqlResultSetOutputSchema(tc.Columns, true)
				var value any = expected
				if len(expected) == 0 {
					if route == "a" {
						value = []any{}
					} else {
						value = nil
					}
				}
				if tc.Affected != nil {
					method = "Exec"
					p.count = int(*tc.Affected)
					wantSchema = sqlMutationOutputSchema()
					value = map[string]any{}
					if route == "b" {
						value = map[string]any{"rowsAffected": float64(*tc.Affected)}
					}
				}
				if tc.Error {
					p.failure = "constraint"
				}
				// 公開API詳細は実ファイルのAnalyzeTemplateを通る。列と別名は固定期待値から比較する。
				detail := httptest.NewRecorder()
				handleNyanDetailWithSnapshot(cfg.Snapshot, detail, httptest.NewRequest("GET", "/nyan/"+tc.Op, nil))
				schemaBytes, _ := json.Marshal(wantSchema)
				schema := decodeTestJSONObject(t, detail.Body.Bytes())["outputSchema"]
				if detail.Code != 200 || !reflect.DeepEqual(schema, decodeTestJSONObject(t, schemaBytes)) {
					t.Fatalf("公開SQLスキーマ %v", schema)
				}
				body := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mutation","arguments":{"route":%q,"step":%q}}}`, route, tc.Step))
				var args []driver.NamedValue
				for i, v := range tc.Args {
					args = append(args, driver.NamedValue{Ordinal: i + 1, Value: v})
				}
				i := 0
				bound := placeholder.ReplaceAllStringFunc(templates[tc.Op], func(string) string { i++; return fmt.Sprintf("@p%d", i) })
				if !reflect.DeepEqual(p.calls, []string{method}) || strings.TrimSpace(p.statement) != strings.TrimSpace(bound) || !reflect.DeepEqual(args, p.args) || i != len(args) {
					t.Fatalf("方式・SQL・別引数 %v %q %v", p.calls, p.statement, p.args)
				}
				wantCalls := 0
				if tc.Affected != nil {
					wantCalls = 1
				}
				if p.affected != wantCalls {
					t.Fatal("RowsAffected呼出し", p.affected)
				}
				if tc.Error {
					if !reflect.DeepEqual(body, errorBody) {
						t.Fatal("制約違反", body)
					}
					return
				}
				want := map[string]any{"value": value}
				if route == "a" {
					want = map[string]any{"success": true, "status": float64(200), "result": value}
				}
				if body["isError"] == true || !reflect.DeepEqual(body["structuredContent"], want) {
					t.Fatal("構造化応答", body)
				}
				blocks := body["content"].([]any)
				if len(blocks) != 1 {
					t.Fatal("text件数")
				}
				block := blocks[0].(map[string]any)
				if block["type"] != "text" || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(block["text"].(string))), want) {
					t.Fatal("text応答")
				}
			})
		}
		for _, fault := range []string{"late", "close", "extra", "advance"} {
			t.Run(route+"/"+fault, func(t *testing.T) {
				p.failure, p.count, p.calls, p.closed, p.affected, p.delivered = fault, 1, nil, 0, 0, 0
				body := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mutation","arguments":{"route":%q,"step":"insert_one"}}}`, route))
				if !reflect.DeepEqual(body, errorBody) || !reflect.DeepEqual(p.calls, []string{"Query"}) || p.closed != 1 || p.affected != 0 || p.delivered != 1 {
					t.Fatal("部分結果・失敗時の呼出し", body, p.calls, p.closed, p.affected)
				}
			})
		}
	}
}

var t09PreciseRoutes = []string{"HTTP", "JSON-RPC", "内部APIディスパッチ", "nyanCallMe", "MCP HTTP", "MCP stdio", "nyanRunSQL"}

func checkR06PreciseRoute(t *testing.T, route string, c *r06Connector, snapshot *APIConfigSnapshot, callMe, direct, payload string, want map[string]any, schemaRejected bool) {
	t.Helper()
	ok := want["success"] == true
	p := decodeTestJSONObject(t, []byte(payload))
	id, amount := p["id"], p["amount"]

	before := c.calls
	switch route {
	case "HTTP":
		req := httptest.NewRequest("POST", "/precise", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handleRequestWithSnapshot(snapshot, w, req)
		if w.Code != int(want["status"].(float64)) || !reflect.DeepEqual(decodeTestJSONObject(t, w.Body.Bytes()), want) {
			t.Fatal("HTTP応答不一致")
		}
	case "JSON-RPC":
		req := httptest.NewRequest("POST", "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"precise","params":`+payload+`}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handleJSONRPCWithSnapshot(snapshot, w, req)
		frame := map[string]any{"jsonrpc": "2.0", "id": float64(1)}
		if ok {
			frame["result"] = map[string]any{"success": true, "result": want["result"]}
		} else {
			frame["error"] = map[string]any{"code": float64(-32602), "message": "Invalid params", "data": map[string]any{"message": "Request check failed", "detail": want["error"], "checkResult": want}}
		}
		if w.Code != int(want["status"].(float64)) || !reflect.DeepEqual(decodeTestJSONObject(t, w.Body.Bytes()), frame) {
			t.Fatalf("JSON-RPC応答 %d %s", w.Code, w.Body.String())
		}
	case "内部APIディスパッチ":
		result, err := executeAPIWithSnapshot(snapshot, "precise", p)
		if err != nil || result.CheckRejected != (!ok) || result.Status != int(want["status"].(float64)) || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(result.Body)), want) {
			t.Fatalf("ディスパッチ結果 CheckRejected=%t Status=%d Body=%s err=%v", result.CheckRejected, result.Status, result.Body, err)
		}
	case "nyanCallMe":
		body, err := runScriptWithSnapshot(snapshot, []string{callMe}, p)
		if err != nil || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(body)), want) {
			t.Fatalf("nyanCallMe応答=%s err=%v", body, err)
		}
	case "MCP HTTP", "MCP stdio":
		assertR06PreciseMCP(t, snapshot, route, payload, want, schemaRejected)
	case "nyanRunSQL":
		body, err := runScriptWithSnapshot(snapshot, []string{direct}, p)
		if ok {
			var rows []any
			if err != nil || json.Unmarshal([]byte(body), &rows) != nil || !reflect.DeepEqual(rows, want["result"]) {
				t.Fatalf("直接SQLの行結果=%s err=%v", body, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "精密数値の入力が不正です") || body != "" {
			t.Fatalf("呼出し元JSによる拒否=%v 本文=%s", err, body)
		}
	}
	assertR06PreciseExampleSQL(t, c, before, id, amount, ok)
}

type t09PreciseCase struct {
	Name         string
	ID, Amount   json.RawMessage
	StoredID     string `json:"stored_id"`
	StoredAmount string `json:"stored_amount"`
}

func t09Cases(t *testing.T) []t09PreciseCase {
	t.Helper()
	var cases []t09PreciseCase
	raw, err := os.ReadFile("tools/sqlserver-t09/cases.json")
	if err != nil || json.Unmarshal(raw, &cases) != nil || len(cases) != 39 {
		t.Fatal("T09固定値")
	}
	return cases
}

func TestT09PreciseRoutes(t *testing.T) {
	c, snapshot := setupR06PreciseExample(t)
	cases := t09Cases(t)
	callMe := writeTestScript(t, `nyanCallMe({api:"precise",id:nyanAllParams.id,amount:nyanAllParams.amount});`)
	direct := writeR06PreciseCaller(t, snapshot.Definitions["precise"].ParamCheck)
	check := func(t *testing.T, route string, i int) {
		t.Helper()
		tc := cases[i]
		ok := tc.StoredID != ""
		want := r06PreciseExampleBody(ok)
		if ok {
			n, err := strconv.ParseInt(tc.StoredID, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			c.row = []driver.Value{n, []byte(tc.StoredAmount)}
			want["result"] = []any{map[string]any{"id": tc.StoredID, "amount": tc.StoredAmount}}
		}
		payload := fmt.Sprintf(`{"id":%s,"amount":%s}`, tc.ID, tc.Amount)
		checkR06PreciseRoute(t, route, c, snapshot, callMe, direct, payload, want, tc.ID[0] != '"' || tc.Amount[0] != '"')
	}
	for _, route := range t09PreciseRoutes {
		for i, tc := range cases {
			t.Run(route+"/"+tc.Name, func(t *testing.T) {
				check(t, route, i)
				if tc.StoredID == "" {
					check(t, route, 9)
				}
			})
		}
	}
}

func TestT09SaveBindings(t *testing.T) {
	c, snapshot := setupR06PreciseExample(t)
	api := snapshot.Definitions["precise"]
	read := func(path string) string {
		t.Helper()
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(contents)
	}
	dir := t.TempDir()
	sqlPath := filepath.Join(dir, "save.sql")
	sqlText := strings.NewReplacer("T09_TABLE", "##nyanql_t09_fixture", "T09_OWNER", "51").Replace(read("tools/sqlserver-t09/save.sql"))
	writeTestFile(t, sqlPath, sqlText)
	api.SQL = []string{sqlPath}
	snapshot = newAPIConfigSnapshot(map[string]APIConfig{"sql_save": api}, snapshot.RootPath, [32]byte{})
	routeJS := read("tools/sqlserver-t09/route.js")
	for _, route := range []string{"a", "b"} {
		script := routeJS
		if route == "b" {
			script = read(api.ParamCheck) + "\n" + script
		}
		// SQLファイルの相対参照を本番と同じ作業先に解決する。
		script = strings.Replace(script, `"./" + operation + ".sql"`, strconv.Quote(sqlPath), 1)
		path := writeTestScript(t, script+fmt.Sprintf(`
preciseOperation(%q,"save",{case_key:nyanAllParams.case_key,id:nyanAllParams.id,amount:nyanAllParams.amount});`, route))
		for i, tc := range t09Cases(t) {
			t.Run(route+"/"+tc.Name, func(t *testing.T) {
				payload := fmt.Sprintf(`{"case_key":%d,"id":%s,"amount":%s}`, i+1, tc.ID, tc.Amount)
				params := decodeTestJSONObject(t, []byte(payload))
				before := c.execCalls
				c.t09Exec = func(q string, args []driver.NamedValue) driver.Result {
					const bound = "INSERT INTO [##nyanql_t09_fixture] (case_key, precise_id, amount) SELECT @p1, CAST(@p2 AS BIGINT), CAST(@p3 AS DECIMAL(38,18)) WHERE OBJECT_ID(N'tempdb..##nyanql_t09_fixture', N'U') = 51;"
					if strings.Join(strings.Fields(q), " ") != bound || len(args) != 3 || args[0].Ordinal != 1 || args[0].Value != int64(i+1) || !reflect.DeepEqual(args[1:], []driver.NamedValue{{Ordinal: 2, Value: params["id"]}, {Ordinal: 3, Value: params["amount"]}}) {
						t.Fatal("保存SQL・別引数の型・値・順序")
					}
					return driver.RowsAffected(1)
				}
				body, err := runScriptWithSnapshot(snapshot, []string{path}, params)
				if err != nil || c.calls != 0 {
					t.Fatal("保存経路", err)
				}
				got := decodeTestJSONObject(t, []byte(body))
				if tc.StoredID != "" {
					write := map[string]any{}
					if route == "b" {
						write["rowsAffected"] = float64(1)
					}
					if c.execCalls != before+1 || !reflect.DeepEqual(got, map[string]any{"write": write}) {
						t.Fatal("保存件数・応答")
					}
				} else {
					want := r06PreciseExampleBody(false)
					if route == "b" {
						want["error"] = "呼出元JSの精密数値検証"
					}
					if c.execCalls != before || !reflect.DeepEqual(got, want) {
						t.Fatal("対象Exec前の入力拒否")
					}
				}
			})
		}
	}
}

// T10ではSQL Serverの型付き列をそのまま製品に渡す。DBの丸め後の入力を
// ドライバで固定し、公開JSONとして期待する桁数・型を7経路で照合する。
type t10Case struct {
	ID, Column      string
	Input, Expected any
}

func t10Spec(t *testing.T) ([]t10Case, map[string]string) {
	t.Helper()
	read := func(name string, value any) {
		raw, err := os.ReadFile(filepath.Join("tools/sqlserver-t10", name))
		if err != nil || json.Unmarshal(raw, value) != nil {
			t.Fatal("T10固定資材", name)
		}
	}
	var cases []t10Case
	var columns map[string]string
	read("cases.json", &cases)
	read("observer/columns.json", &columns)
	if len(cases) != 43 || len(columns) != 20 {
		t.Fatal("T10ケース・列数")
	}
	// 先頭・中央・末尾のマーカー位置は文字単位で組み立てる。
	expand := func(value any) any {
		pattern, ok := value.(map[string]any)
		if !ok {
			return value
		}
		n := int(pattern["length"].(float64))
		marks := []rune(pattern["marks"].(string))
		chars := []rune(strings.Repeat(string(marks[1]), n))
		chars[0], chars[n/2], chars[n-1] = marks[0], marks[2], marks[3]
		return string(chars)
	}
	for i := range cases {
		cases[i].Input = expand(cases[i].Input)
		cases[i].Expected = expand(cases[i].Expected)
	}
	return cases, columns
}

func t10DriverValue(t *testing.T, decl string, v any) (r06Meta, driver.Value) {
	t.Helper()
	typ, params, _ := strings.Cut(decl, "(")
	m := r06Meta{name: typ}
	layout := ""
	switch typ {
	case "DATE":
		layout = "2006-01-02"
	case "TIME":
		layout = "15:04:05"
	case "SMALLDATETIME", "DATETIME", "DATETIME2":
		layout = "2006-01-02T15:04:05"
	case "DATETIMEOFFSET":
		layout = time.RFC3339Nano
	}
	if typ == "TIME" || typ == "DATETIME2" || typ == "DATETIMEOFFSET" {
		scale, err := strconv.Atoi(strings.TrimSuffix(params, ")"))
		if err != nil {
			t.Fatal(err)
		}
		m.s, m.ok = int64(scale), true
	}
	if v == nil {
		return m, nil
	}
	if layout != "" {
		clock, err := time.Parse(layout, v.(string))
		if err != nil {
			t.Fatal(err)
		}
		return m, clock
	}
	if typ == "INT" {
		return m, int64(v.(float64))
	}
	return m, v
}

func TestT10TypedRoutes(t *testing.T) {
	c, _ := setupR06PreciseExample(t)
	cases, cols := t10Spec(t)
	file := filepath.Join(t.TempDir(), "read.sql")
	c.columns = []string{"case_key", "cell"}
	for i, tc := range cases {
		meta, value := t10DriverValue(t, cols[tc.Column], tc.Expected)
		c.meta = []r06Meta{{name: "INT"}, meta}
		key := int64(i + 101)
		c.row = []driver.Value{key, value}
		writeTestFile(t, file, "SELECT case_key, ["+tc.Column+"] AS cell FROM t")
		for _, route := range []string{"HTTP", "JSON-RPC", "内部API", "nyanCallMe", "nyanRunSQL", "MCP-HTTP", "MCP-stdio"} {
			t.Run(tc.ID+"/"+route, func(t *testing.T) {
				before, exec := c.calls, c.execCalls
				got, err := r05Route(t, route, []string{file})
				want := []any{map[string]any{"case_key": float64(key), "cell": tc.Expected}}
				if err != nil || !reflect.DeepEqual(got, want) || c.calls-before != 1 || c.execCalls != exec {
					t.Fatal("型・桁・対象Query/Execの不一致", err)
				}
			})
		}
	}
}

func TestT10Bindings(t *testing.T) {
	c, _ := setupR06PreciseExample(t)
	cases, cols := t10Spec(t)
	dir := t.TempDir()
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("tools/sqlserver-t10", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	routeJS := read("route.js")
	defs := map[string]APIConfig{}
	for col, typ := range cols {
		for _, op := range []string{"save", "read"} {
			path := filepath.Join(dir, op+"_"+col+".sql")
			sqlText := strings.NewReplacer("T10_TABLE", "##nyanql_t10_fixture", "T10_OWNER", "51", "T10_COLUMN", col, "T10_TYPE", typ).Replace(read(op + ".sql"))
			writeTestFile(t, path, sqlText)
			defs[op+"_"+col] = APIConfig{SQL: []string{path}}
		}
	}
	snapshot := newAPIConfigSnapshot(defs, filepath.Join(dir, "api.json"), [32]byte{})
	for i, tc := range cases {
		key := int64(101 + i)
		kind := "string"
		if tc.Column == "b" {
			kind = "boolean"
		} else if tc.Column == "n" {
			kind = "number"
		}
		payload, err := json.Marshal(tc.Input)
		if err != nil {
			t.Fatal(err)
		}
		params := map[string]any{"case_key": key, "column": tc.Column, "payload": string(payload)}
		wantArg := tc.Input
		if n, ok := wantArg.(float64); ok {
			wantArg = int64(n)
		}
		for _, route := range []string{"a", "b"} {
			for _, op := range []string{"save", "read"} {
				t.Run(tc.ID+"/"+route+"/"+op, func(t *testing.T) {
					src := routeJS + fmt.Sprintf("\nrunCase(%q,%q,nyanAllParams,{%q:%q});", route, op, tc.Column, kind)
					js := filepath.Join(dir, "route.js")
					writeTestFile(t, js, src)
					before, exec := c.calls, c.execCalls
					c.t09Exec = func(q string, args []driver.NamedValue) driver.Result {
						want := "INSERT INTO [##nyanql_t10_fixture] (case_key, [" + tc.Column + "]) SELECT @p1, CAST(@p2 AS " + cols[tc.Column] + ") WHERE OBJECT_ID(N'tempdb..##nyanql_t10_fixture', N'U') = 51;"
						if strings.Join(strings.Fields(q), " ") != want || !reflect.DeepEqual(args, []driver.NamedValue{{Ordinal: 1, Value: key}, {Ordinal: 2, Value: wantArg}}) {
							t.Fatal("保存SQL・別引数の不一致")
						}
						return driver.RowsAffected(1)
					}
					meta, value := t10DriverValue(t, cols[tc.Column], tc.Expected)
					c.columns = []string{"case_key", "cell"}
					c.meta = []r06Meta{{name: "INT"}, meta}
					c.row = []driver.Value{key, value}
					body, err := runScriptWithSnapshot(snapshot, []string{js}, params)
					if err != nil {
						t.Fatal("経路JS", err)
					}
					got := decodeTestJSONObject(t, []byte(body))
					if op == "save" {
						write := map[string]any{}
						if route == "b" {
							write["rowsAffected"] = float64(1)
						}
						if c.calls != before || c.execCalls != exec+1 || !reflect.DeepEqual(got, map[string]any{"write": write}) {
							t.Fatal("保存応答・呼出し回数")
						}
					} else {
						jsKind := kind
						if tc.Expected == nil {
							jsKind = "null"
						}
						wantSQL := "SELECT case_key, [" + tc.Column + "] AS cell FROM [##nyanql_t10_fixture] WHERE case_key = @p1 AND OBJECT_ID(N'tempdb..##nyanql_t10_fixture', N'U') = 51;"
						want := map[string]any{"row": map[string]any{"case_key": float64(key), "cell": tc.Expected}, "js_type": jsKind}
						if c.calls != before+1 || c.execCalls != exec || strings.Join(strings.Fields(c.query), " ") != wantSQL || !reflect.DeepEqual(c.args, []driver.NamedValue{{Ordinal: 1, Value: key}}) || !reflect.DeepEqual(got, want) {
							t.Fatal("型付き再取得SQL・別引数・応答")
						}
					}
				})
			}
		}
	}
}

// 実観測器を標準入出力から駆動する。SQL Serverの代わりに固定RowsとTxを供給する。
const t10ObserverToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const t10ObserverTable = "##nyanql_t10_" + t10ObserverToken

type t10ObserverDriver struct {
	rows                                    [][]driver.Value
	names                                   []string
	owner                                   driver.Value
	begins, drops, commits, queries, closes int
	stateFault, ownerFault                  bool
}

type t10Connector struct{ p *t10ObserverDriver }

func (c t10Connector) Driver() driver.Driver                        { return nil }
func (c t10Connector) Connect(context.Context) (driver.Conn, error) { return c.p, nil }
func (p *t10ObserverDriver) Close() error                           { p.closes++; return nil }
func (p *t10ObserverDriver) Prepare(string) (driver.Stmt, error)    { return nil, errors.New("未使用") }
func (p *t10ObserverDriver) Begin() (driver.Tx, error)              { p.begins++; return p, nil }
func (p *t10ObserverDriver) Commit() error                          { p.commits++; return nil }
func (p *t10ObserverDriver) Rollback() error                        { return nil }
func (p *t10ObserverDriver) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	switch {
	case strings.HasPrefix(q, "SET IMPLICIT_TRANSACTIONS OFF;"):
	case strings.HasPrefix(q, "CREATE TABLE ["+t10ObserverTable+"]"):
		p.owner = int64(51)
	case q == "DROP TABLE ["+t10ObserverTable+"]":
		p.drops++
		p.owner = nil
	default:
		return nil, errors.New("未定義のExec")
	}
	return driver.RowsAffected(0), nil
}
func (p *t10ObserverDriver) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	p.queries++
	var row []driver.Value
	switch {
	case strings.Contains(q, "ORIGINAL_LOGIN()"):
		row = []driver.Value{"nyanql_sqlserver_test", "nyanql_probe_login", int64(61), "17.0.5065.9", "Standard Developer Edition (64-bit)", int64(170)}
	case q == "SELECT CAST(@@SPID AS int)":
		row = []driver.Value{int64(61)}
	case q == "SELECT @@TRANCOUNT, XACT_STATE()":
		row = []driver.Value{int64(0), int64(0)}
		if p.stateFault && p.commits == 1 {
			row[0] = int64(1)
		}
	case strings.HasPrefix(q, "SELECT OBJECT_ID("):
		row = []driver.Value{p.owner}
		if p.ownerFault && p.begins == 2 {
			row[0] = int64(52)
		}
	case strings.Contains(q, "TABLOCKX,HOLDLOCK"):
		row = []driver.Value{int64(1)}
	case strings.HasPrefix(q, "SELECT TOP (101) case_key,"):
		want := "SELECT TOP (101) case_key,[" + strings.Join(p.names[1:], "],[") + "] FROM [" + t10ObserverTable + "] WITH (READCOMMITTEDLOCK) WHERE OBJECT_ID(N'tempdb..'+@p1,N'U')=@p2 ORDER BY case_key"
		if q != want {
			return nil, errors.New("独立観測のSQL")
		}
		return &r06Rows{&r06Connector{columns: p.names}, p.rows}, nil
	default:
		return nil, errors.New("未定義のQuery")
	}
	return &r06Rows{&r06Connector{columns: make([]string, len(row))}, [][]driver.Value{row}}, nil
}
func TestT10Observer(t *testing.T) {
	cases, cols := t10Spec(t)
	var names []string
	for col := range cols {
		names = append(names, col)
	}
	sort.Strings(names)
	names = append([]string{"case_key"}, names...)
	var rows [][]driver.Value
	for i, tc := range cases {
		r := make([]driver.Value, len(names))
		r[0] = int64(101 + i)
		for j, col := range names {
			if tc.Column == col {
				_, r[j] = t10DriverValue(t, cols[col], tc.Expected)
			}
		}
		rows = append(rows, r)
	}
	for _, tc := range []struct {
		name, tail    string
		success       bool
		begins, drops int
	}{
		{"正常", "rows\ncleanup\n", true, 2, 1},
		{"未完了cleanup", "cleanup", false, 1, 0},
		{"CRだけ", "cleanup\r", false, 1, 0},
		{"EOF", "", false, 1, 0},
		{"未完了rows", "rows", false, 1, 0},
		{"長すぎる要求", strings.Repeat("x", 128) + "\ncleanup\n", false, 1, 0},
		{"所有不一致", "cleanup\n", false, 2, 0},
		{"Tx安全未確認", "cleanup\n", false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &t10ObserverDriver{names: names, rows: rows, stateFault: tc.name == "Tx安全未確認", ownerFault: tc.name == "所有不一致"}
			db := sql.OpenDB(t10Connector{p})
			var buf bytes.Buffer
			ok := t10obs.RunSession(db, t10ObserverToken, strings.NewReader("identity\nauthorize 62\ncreate\n"+tc.tail), &buf)
			if ok != tc.success || p.begins != tc.begins || p.drops != tc.drops || p.closes != 1 || db.Stats().OpenConnections != 0 {
				t.Fatalf("後始末: 成功=%t Begin=%d DROP=%d Close=%d Query=%d", ok, p.begins, p.drops, p.closes, p.queries)
			}
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if tc.success {
				if len(lines) != 6 {
					t.Fatal("観測応答数")
				}
				got := decodeTestJSONObject(t, []byte(lines[4]))
				want := map[string]any{"ok": true, "spid": float64(61), "count": float64(43), "digest": "5e93619a56537006912babafd717575e1fbac8e8ce0b53728ae604880958dc27"}
				if !reflect.DeepEqual(got, want) {
					t.Fatal("43行の順序・型付きダイジェスト")
				}
				cleanup := decodeTestJSONObject(t, []byte(lines[5]))
				if cleanup["ok"] != true || cleanup["absent"] != true || cleanup["pool_closed"] != true || cleanup["connection_released"] != true {
					t.Fatal("明示cleanup証跡")
				}
			} else if tc.begins == 1 && !p.stateFault && (len(lines) != 4 || p.queries != 7 || p.commits != 1) {
				t.Fatal("未完了要求後にSQLまたは応答が増加")
			}
		})
	}
}

// 固定ドライバが渡す型付き列を7経路に返し、対象Queryの実行・Rows解放とプール返却を計測する。
func TestT11TypedRoutes(t *testing.T) {
	c, _ := setupR06PreciseExample(t)
	limits := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = limits })
	config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: 3, MaxBytes: 1024}
	var vectors []struct {
		ID, Type      string
		Stored, Value *string
	}
	raw, err := os.ReadFile("tools/sqlserver-t11/vectors.json")
	if err != nil || json.Unmarshal(raw, &vectors) != nil || len(vectors) != 12 {
		t.Fatal("T11固定ベクトル")
	}
	path := filepath.Join(t.TempDir(), "op.sql")
	writeTestFile(t, path, "SELECT v FROM source")
	for _, route := range []string{"HTTP", "JSON-RPC", "内部API", "nyanCallMe", "nyanRunSQL", "MCP-HTTP", "MCP-stdio"} {
		t.Run(route, func(t *testing.T) {
			check := func(name string, want []any, failure string) {
				t.Helper()
				before, execs, closed := c.calls, c.execCalls, c.closed
				body, err := r05Route(t, route, []string{path})
				if c.calls != before+1 || c.execCalls != execs || c.closed != closed+1 || db.Stats().InUse != 0 {
					t.Fatalf("%s: 対象Query/Exec・Rows解放・プール返却", name)
				}
				if failure == "" {
					if err != nil || !reflect.DeepEqual(body, want) {
						t.Fatalf("%s: 正常応答の不一致 %v", name, err)
					}
					return
				}
				if err == nil || body != nil {
					t.Fatalf("%s: 部分成功またはエラー欠落", name)
				}
				// 内部経路では元の固定原因も照合する。外部経路には各入口のエラー契約がある。
				switch route {
				case "内部API", "nyanCallMe", "nyanRunSQL":
					if !strings.Contains(err.Error(), failure) {
						t.Fatalf("%s: 原因の不一致 %v", name, err)
					}
				}
			}
			for _, v := range vectors {
				typeName, _, _ := strings.Cut(v.Type, "(")
				c.columns, c.meta = []string{"v"}, []r06Meta{{name: typeName}}
				c.row, c.extra = []driver.Value{nil}, nil
				var want any
				if v.Stored != nil {
					b, err := hex.DecodeString(*v.Stored)
					if err != nil {
						t.Fatal(err)
					}
					c.row[0], want = b, *v.Value
				}
				check(v.ID, []any{map[string]any{"v": want}}, "")
			}
			c.columns, c.meta = []string{"n"}, []r06Meta{{name: "INT"}}
			c.row = []driver.Value{int64(1)}
			var want []any
			for i := 1; i <= 4; i++ {
				want = append(want, map[string]any{"n": float64(i)})
				if i > 1 {
					c.extra = append(c.extra, []driver.Value{int64(i)})
				}
				if i == 4 {
					check("4行", nil, "maximum row count of 3")
				} else {
					check("行数対照", want, "")
				}
			}
			c.extra = nil
			check("件数拒否後の回復", want[:1], "")
			c.columns, c.meta = []string{"bin", "pad"}, []r06Meta{{name: "VARBINARY"}, {name: "VARCHAR"}}
			for _, n := range []int{998, 999, 1000, 999} {
				pad := strings.Repeat("a", n)
				c.row = []driver.Value{[]byte{0, 255, 128}, pad}
				if n == 1000 {
					check("1025バイト", nil, "maximum JSON size of 1024 bytes")
				} else {
					check("上限内・回復", []any{map[string]any{"bin": "AP+A", "pad": pad}}, "")
				}
			}
		})
	}
}

func TestT11SizeAccounting(t *testing.T) {
	c, _ := setupR06PreciseExample(t)
	limits := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = limits })
	c.columns, c.meta = []string{"bin"}, []r06Meta{{name: "VARBINARY"}}
	for _, n := range []int{756, 769} {
		c.row = []driver.Value{bytes.Repeat([]byte{250}, n)}
		config.SQLResultLimits = SQLResultLimitsConfig{MaxBytes: 2048}
		got, err := r06ReadJSON(t, c)
		want := `[{"bin":"` + base64.StdEncoding.EncodeToString(c.row[0].([]byte)) + `"}]`
		if err != nil || string(got) != want {
			t.Fatal("Base64変換後の全JSON")
		}
		config.SQLResultLimits.MaxBytes = 1024
		got, err = r06ReadJSON(t, c)
		if n == 769 {
			if got != nil || err == nil || err.Error() != "SQL result exceeds the maximum JSON size of 1024 bytes" {
				t.Fatal("Base64の残量超過", err)
			}
		} else if err != nil || string(got) != want {
			t.Fatal("Base64の正常対照")
		}
	}
	// HTML文字・UTF-8・空文字・NULLを含む2行。独立したリテラルで区切りも含めて測る。
	c.columns, c.meta = []string{"i", "v", "x"}, []r06Meta{{name: "INT"}, {name: "NVARCHAR"}, {name: "VARCHAR"}}
	c.row = []driver.Value{int64(1), "猫<&>\"\n\\", nil}
	const prefix = `[{"i":1,"v":"猫\u003c\u0026\u003e\"\n\\","x":null},{"i":2,"v":"`
	const suffix = `","x":""}]`
	for _, size := range []int{1024, 1025} {
		pad := strings.Repeat("a", size-len(prefix)-len(suffix))
		c.extra = [][]driver.Value{{int64(2), pad, ""}}
		config.SQLResultLimits.MaxBytes = size
		got, err := r06ReadJSON(t, c)
		if err != nil || string(got) != prefix+pad+suffix || len(got) != size {
			t.Fatal("UTF-8最終JSONのバイト数", size, err)
		}
		config.SQLResultLimits.MaxBytes = size - 1
		got, err = r06ReadJSON(t, c)
		if err == nil || got != nil || !strings.Contains(err.Error(), "maximum JSON size") {
			t.Fatal("累積サイズ超過・部分結果")
		}
	}
}

func TestT11CaughtLimitRollback(t *testing.T) {
	c, _ := setupR06PreciseExample(t)
	limits := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = limits })
	dir := t.TempDir()
	c.sqlitePath = filepath.Join(dir, "tx.sqlite")
	reader, err := sql.Open("sqlite3", c.sqlitePath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.Exec("CREATE TABLE saved(n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	insert, read := filepath.Join(dir, "insert.sql"), filepath.Join(dir, "read.sql")
	writeTestFile(t, insert, "INSERT INTO saved VALUES(1)")
	writeTestFile(t, read, "SELECT v FROM source")
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"lookup": {SQL: []string{read}}}, filepath.Join(dir, "api.json"), [32]byte{})
	c.columns, c.meta = []string{"v"}, []r06Meta{{name: "VARBINARY"}}
	for _, call := range []string{"nyanCallMe({api:'lookup'})", fmt.Sprintf("nyanRunSQL(%q)", read)} {
		for _, kind := range []string{"row count", "JSON size"} {
			config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: 1, MaxBytes: 1024}
			c.row, c.extra = []driver.Value{[]byte{1}}, [][]driver.Value{{[]byte{2}}}
			if kind == "JSON size" {
				c.row, c.extra = []driver.Value{make([]byte, 769)}, nil
			}
			script := writeTestScript(t, fmt.Sprintf(`nyanRunSQL(%q); try { %s; } catch (e) { nyanAllParams.caught = String(e); } ({ok:true});`, insert, call))
			params := map[string]any{}
			before, execs, closed := c.calls, c.execCalls, c.closed
			_, err := runScriptWithSnapshot(snapshot, []string{script}, params)
			caught, ok := params["caught"].(string)
			if err == nil || !ok || !strings.Contains(caught, "maximum "+kind) || c.calls != before+1 || c.execCalls != execs+1 || c.closed != closed+1 || db.Stats().InUse != 0 {
				t.Fatalf("捕捉後の失敗・原因・呼出し数 %s: %v", kind, err)
			}
			var count int
			if err := reader.QueryRow("SELECT COUNT(*) FROM saved").Scan(&count); err != nil || count != 0 {
				t.Fatal("先行書込みのRollback", count, err)
			}
		}
	}
}

// 公開入口ではHTTPコードと応答全体を比較し、部分行・成功値の混入も検出する。
func TestT11PublicLimitErrors(t *testing.T) {
	c, _ := setupR06PreciseExample(t)
	limits := config.SQLResultLimits
	t.Cleanup(func() { config.SQLResultLimits = limits })
	config.SQLResultLimits = SQLResultLimitsConfig{MaxRows: 3, MaxBytes: 1024}
	c.columns, c.meta = []string{"v"}, []r06Meta{{name: "VARBINARY"}}
	dir := t.TempDir()
	path := filepath.Join(dir, "read.sql")
	writeTestFile(t, path, "SELECT v FROM source")
	snapshot := newAPIConfigSnapshot(map[string]APIConfig{"op": {SQL: []string{path}}}, filepath.Join(dir, "api.json"), [32]byte{})
	for _, cause := range []string{"SQL result exceeds the maximum row count of 3", "SQL result exceeds the maximum JSON size of 1024 bytes"} {
		c.row, c.extra = []driver.Value{[]byte{1}}, [][]driver.Value{{nil}, {nil}, {nil}}
		if strings.Contains(cause, "size") {
			c.row, c.extra = []driver.Value{make([]byte, 769)}, nil
		}
		for _, route := range []string{"HTTP", "JSON-RPC", "MCP-HTTP", "MCP-stdio"} {
			before, execs, closed := c.calls, c.execCalls, c.closed
			var got, want map[string]any
			switch route {
			case "HTTP", "JSON-RPC":
				rec := httptest.NewRecorder()
				if route == "HTTP" {
					handleRequestWithSnapshot(snapshot, rec, httptest.NewRequest("GET", "/op", nil))
					want = map[string]any{"status": float64(500), "success": false, "error": map[string]any{"message": "Error formatting results"}}
				} else {
					req := httptest.NewRequest("POST", "/nyan-rpc", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"op","params":{}}`))
					req.Header.Set("Content-Type", "application/json")
					handleJSONRPCWithSnapshot(snapshot, rec, req)
					want = map[string]any{"jsonrpc": "2.0", "id": float64(1), "error": map[string]any{"code": float64(-32603), "message": "Error formatting SQL results", "data": cause}}
				}
				if rec.Code != 500 {
					t.Fatal(route, rec.Code)
				}
				got = decodeTestJSONObject(t, rec.Body.Bytes())
			default:
				server := APIConfig{Type: apiTypeMCP, Transport: "streamable_http", Tools: []MCPToolConfig{{API: "op"}}}
				msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"op","arguments":{}}}`
				if route == "MCP-HTTP" {
					rec := performTestMCPRequest(t, snapshot, server, msg, "")
					got = decodeTestJSONObject(t, rec.Body.Bytes())
				} else {
					server.Transport = "stdio"
					state := mcpStdioReady
					res, _ := handleMCPStdioMessage(snapshot, "mcp", server, &state, []byte(msg))
					raw, err := json.Marshal(res)
					if err != nil {
						t.Fatal(err)
					}
					got = decodeTestJSONObject(t, raw)
				}
				want = map[string]any{"jsonrpc": "2.0", "id": float64(1), "result": map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Tool execution failed"}}}}
			}
			if !reflect.DeepEqual(got, want) || c.calls != before+1 || c.execCalls != execs || c.closed != closed+1 || db.Stats().InUse != 0 {
				t.Fatalf("%s: 境界エラーの外形・解放 %v", route, got)
			}
		}
	}
}

// T12の専有接続でJSON変換前の列を位置順に採取する。対象は値が既知の1行以下のSELECT。
func t12OrderedProjection(ctx context.Context, conn *sql.Conn, query string, args []any) ([]string, []any, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	if !rows.Next() {
		return names, nil, rows.Err()
	}
	values, dest := make([]any, len(names)), make([]any, len(names))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, nil, err
	}
	if rows.Next() {
		return nil, nil, errors.New("射影の行数超過")
	}
	return names, values, rows.Err()
}

func t12Detail(t *testing.T, snapshot *APIConfigSnapshot, name string) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	handleNyanDetailWithSnapshot(snapshot, w, httptest.NewRequest("GET", "/nyan/"+name, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("API詳細 %s HTTP %d", name, w.Code)
	}
	return decodeTestJSONObject(t, w.Body.Bytes())
}

func TestT12ArrayProjection(t *testing.T) {
	probe := &r06Connector{}
	r08UseProbe(t, probe)
	cfg, err := loadAPIConfigFile("tools/sqlserver-t12/api.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, api := range []string{"array_a", "array_b"} {
		param := "v"
		if api == "array_b" {
			param = "ids"
		}
		detail := t12Detail(t, cfg.Snapshot, api)
		input, output := detail["inputSchema"].(map[string]any), detail["outputSchema"].(map[string]any)
		fields := input["properties"].(map[string]any)
		if !reflect.DeepEqual(fields[param], map[string]any{}) || validateJSONSchemaValue(input, map[string]any{}) == nil {
			t.Fatal("射影パラメータの公開定義", input)
		}
		for _, tc := range []struct {
			name           string
			ids            []int
			projection, in string
			columns        []string
			values         []driver.Value
			jsonRow        string
			fits           bool
		}{
			{"empty", []int{}, "NULL", "NULL", []string{"actual"}, []driver.Value{nil}, `{"actual":null}`, true},
			{"one", []int{1}, "@p1", "@p2", []string{"actual"}, []driver.Value{int64(1)}, `{"actual":1}`, true},
			{"two", []int{1, 2}, "@p1,@p2", "@p3,@p4", []string{"", "actual"}, []driver.Value{int64(1), int64(2)}, `{"":1,"actual":2}`, false},
			{"three", []int{1, 2, 3}, "@p1,@p2,@p3", "@p4,@p5,@p6", []string{"", "", "actual"}, []driver.Value{int64(1), int64(2), int64(3)}, `{"":2,"actual":3}`, false},
			{"same_name", []int{1, 2}, "@p1,@p2", "@p3,@p4", []string{"actual", "actual"}, []driver.Value{int64(1), int64(2)}, `{"actual":2}`, true},
			{"no_match", []int{10}, "@p1", "@p2", []string{"actual"}, []driver.Value{int64(10)}, `{"actual":10}`, true},
		} {
			t.Run(api+"/"+tc.name, func(t *testing.T) {
				q := "SELECT " + tc.projection + " AS actual"
				bind := append([]int(nil), tc.ids...)
				values := tc.values
				if api == "array_b" {
					q += " WHERE 1 IN (" + tc.in + ")"
					bind = append(bind, tc.ids...)
					if tc.name == "empty" || tc.name == "no_match" {
						values = nil
					}
				}
				q += ";"
				probe.row, probe.columns = values, tc.columns
				probe.meta = make([]r06Meta, len(tc.columns))
				for i := range probe.meta {
					probe.meta[i].name = "INT"
				}
				payload, err := json.Marshal(map[string]any{param: tc.ids})
				if err != nil {
					t.Fatal(err)
				}
				if validateJSONSchemaValue(input, decodeTestJSONObject(t, payload)) != nil {
					t.Fatal("入力スキーマ")
				}
				req := httptest.NewRequest("POST", "/"+api, bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				before, closed, execs := probe.calls, probe.closed, probe.execCalls
				handleRequestWithSnapshot(cfg.Snapshot, w, req)
				if w.Code != 200 || probe.calls != before+1 || probe.closed != closed+1 || probe.execCalls != execs || strings.TrimSpace(probe.query) != q || len(probe.args) != len(bind) {
					t.Fatalf("HTTP=%d SQL=%q 引数数=%d", w.Code, probe.query, len(probe.args))
				}
				args := make([]any, len(bind))
				for i, n := range bind {
					args[i] = float64(n) // HTTP JSONの数値はfloat64で取り込まれる。
					if probe.args[i] != (driver.NamedValue{Ordinal: i + 1, Value: args[i]}) {
						t.Fatalf("引数%d 型%T", i+1, probe.args[i].Value)
					}
				}
				want := []any{}
				if values != nil {
					want = append(want, decodeTestJSONObject(t, []byte(tc.jsonRow)))
				}
				body := decodeTestJSONObject(t, w.Body.Bytes())
				if !reflect.DeepEqual(body, map[string]any{"success": true, "status": float64(200), "result": want}) || (validateJSONSchemaValue(output, body) == nil) != tc.fits {
					t.Fatalf("固定行またはスキーマ判定の差異 %v", body)
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
				defer cancel()
				conn, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				names, raw, err := t12OrderedProjection(ctx, conn, q, args)
				closeErr := conn.Close()
				if err != nil || closeErr != nil || !reflect.DeepEqual(names, tc.columns) || len(raw) != len(values) || db.Stats().InUse != 0 {
					t.Fatal("変換前の列順・行取得・接続返却", err, closeErr)
				}
				for i := range values {
					if raw[i] != values[i] {
						t.Fatalf("変換前の列%dの値", i+1)
					}
				}
			})
		}
	}
}

// 自動生成列の型は自由。明示スキーマだけが値の型・NULLにも制約を課す。
func TestT12PublishedSchemaControls(t *testing.T) {
	probe := &r06Connector{columns: []string{"id", "label"}, meta: []r06Meta{{name: "INT"}, {name: "NVARCHAR"}}, row: []driver.Value{int64(1), "日本語"}}
	r08UseProbe(t, probe)
	cfg, err := loadAPIConfigFile("tools/sqlserver-t12/api.json")
	if err != nil {
		t.Fatal(err)
	}
	automatic := t12Detail(t, cfg.Snapshot, "lookup")["outputSchema"].(map[string]any)
	req := httptest.NewRequest("POST", "/lookup", strings.NewReader(`{"ids":[1]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handleRequestWithSnapshot(cfg.Snapshot, w, req)
	want := map[string]any{"id": float64(1), "label": "日本語"}
	wantRows := []any{want}
	httpBody := decodeTestJSONObject(t, w.Body.Bytes())
	if w.Code != 200 || !reflect.DeepEqual(httpBody, map[string]any{"success": true, "status": float64(200), "result": wantRows}) || validateJSONSchemaValue(automatic, httpBody) != nil {
		t.Fatal("自動スキーマ・HTTP公開応答", httpBody)
	}
	for _, transport := range []string{"t12_http", "t12"} {
		t.Run(transport, func(t *testing.T) {
			send := r08MCPClient(t, cfg.Snapshot, transport)
			tools := send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)["tools"].([]any)
			defs := map[string]map[string]any{}
			for _, item := range tools {
				tool := item.(map[string]any)
				defs[tool["name"].(string)] = tool
			}
			if len(tools) != 3 || defs["rollback"] == nil || defs["via_sql"] == nil || defs["via_api"] == nil {
				t.Fatal("ツール一覧")
			}
			if _, ok := defs["via_sql"]["outputSchema"]; ok {
				t.Fatal("未宣言の出力スキーマ")
			}
			explicit := defs["via_api"]["outputSchema"].(map[string]any)
			input := defs["via_api"]["inputSchema"].(map[string]any)
			if validateJSONSchemaValue(input, map[string]any{"ids": []any{1}}) != nil || validateJSONSchemaValue(input, map[string]any{"ids": []any{"1"}}) == nil || validateJSONSchemaValue(input, map[string]any{"ids": []any{1}, "legacy": "x"}) == nil {
				t.Fatal("明示入力スキーマ優先順位")
			}
			// 入力スキーマ違反はSQL到達前で止まり、直後の正常要求は通る。
			before, beforeExec := probe.calls, probe.execCalls
			rejected := send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"via_api","arguments":{"ids":["1"]}}}`)
			expectedError := map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Tool arguments did not match the input schema"}}}
			if !reflect.DeepEqual(rejected, expectedError) || probe.calls != before || probe.execCalls != beforeExec {
				t.Fatal("入力不正時の固定エラーまたは対象SQL回数")
			}
			for index, tool := range []string{"via_api", "via_sql"} {
				reply := send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":{"ids":[1]}}}`, 4+index, tool))
				body := map[string]any{"rows": wantRows}
				blocks := reply["content"].([]any)
				if reply["isError"] == true || len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "text" || !reflect.DeepEqual(body, reply["structuredContent"]) || !reflect.DeepEqual(body, decodeTestJSONObject(t, []byte(blocks[0].(map[string]any)["text"].(string)))) {
					t.Fatalf("%sのJS公開応答", tool)
				}
			}
			// 宣言と外形検査とを分ける。outCheck自体は成功を返す固定JS。
			func() {
				old := probe.row
				defer func() { probe.row = old }()
				probe.row = []driver.Value{int64(1), nil}
				result := send(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"via_api","arguments":{"ids":[1]}}}`)
				invalid := map[string]any{"rows": []any{map[string]any{"id": float64(1), "label": nil}}}
				content := result["content"].([]any)
				if result["isError"] == true || !reflect.DeepEqual(result["structuredContent"], invalid) ||
					len(content) != 1 || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(content[0].(map[string]any)["text"].(string))), invalid) ||
					validateJSONSchemaValue(explicit, invalid) == nil {
					t.Fatal("受信した型不一致と公開スキーマを区別できない")
				}
			}()
			for _, tc := range []struct {
				name           string
				rows           any
				auto, declared bool
			}{
				{"正常", wantRows, true, true}, {"0行", []any{}, true, true},
				{"型違い", []any{map[string]any{"id": "1", "label": "日本語"}}, true, false},
				{"NULL", []any{map[string]any{"id": nil, "label": "日本語"}}, true, false},
				{"欠落", []any{map[string]any{"id": 1}}, false, false},
				{"余分", []any{map[string]any{"id": 1, "label": "日本語", "extra": 0}}, false, false},
				{"形状", map[string]any{}, false, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					a := map[string]any{"success": true, "status": 200, "result": tc.rows}
					b := map[string]any{"rows": tc.rows}
					if (validateJSONSchemaValue(automatic, a) == nil) != tc.auto || (validateJSONSchemaValue(explicit, b) == nil) != tc.declared {
						t.Fatal("公開スキーマの適合判定")
					}
				})
			}
		})
	}
}

// T12-Dの試験SQLは合成値のSELECTのみ。Columnsの順序を保ち、行mapにする前に照合する。
const t12DDir = "tools/sqlserver-t12/projection"

type t12DCase struct {
	ID, API, Query string
	Params         map[string]any
	Args           []any
	Columns        []*string // nil は別名を指定していない式。実列名を予測しない。
	Rows           [][]any
}

func t12DFixtures(t *testing.T) (*APIConfigSnapshot, []t12DCase) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(t12DDir, "cases.json"))
	var cases []t12DCase
	if err != nil || json.Unmarshal(data, &cases) != nil || len(cases) != 19 {
		t.Fatal("固定ケース一覧")
	}
	dir := t.TempDir()
	for _, name := range []string{"api.json", "array_a.sql", "array_b.sql", "in_only.sql", "distinct_names.sql", "same_name.sql", "expressions.sql", "conditional.sql", "quoted.sql", "via_api.js", "via_sql.js", "input.js", "out.js"} {
		source := t12DDir
		if name == "array_a.sql" || name == "array_b.sql" {
			source = filepath.Dir(source)
		}
		body, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			t.Fatal("固定資材読取り")
		}
		writeTestFile(t, filepath.Join(dir, name), string(body))
	}
	cfg, err := loadAPIConfigFile(filepath.Join(dir, "api.json"))
	if err != nil {
		t.Fatal("射影設定ロード")
	}
	return cfg.Snapshot, cases
}

type t12DColumn struct {
	Position               int
	Name, DBType, ScanType string
	Nullable               *bool
	Length                 *int64
	Precision, Scale       *int64
}
type t12DValue struct {
	GoType string
	Value  any
	Known  bool
}
type t12DRaw struct {
	Columns            []t12DColumn
	Rows               [][]t12DValue
	ExtraRow, ExtraSet bool
	RowsErr, Close     string
}

type t12DRows interface {
	Columns() ([]string, error)
	ColumnTypes() ([]*sql.ColumnType, error)
	Next() bool
	Scan(...any) error
	Err() error
	NextResultSet() bool
	Close() error
}

func t12DValueOf(v any) t12DValue {
	result := t12DValue{GoType: fmt.Sprintf("%T", v)}
	if v == nil {
		result.Known = true
		return result
	}
	if text, ok := v.(string); ok {
		switch text {
		case "0", "1", "2", "3", "10", "11", "22":
			result.Value = text
			result.Known = true
		}
		return result
	}
	var n float64
	switch x := reflect.ValueOf(v); x.Kind() {
	case reflect.Int, reflect.Int16, reflect.Int32, reflect.Int64:
		n = float64(x.Int())
	case reflect.Float32, reflect.Float64:
		n = x.Float()
	default:
		return result
	}
	switch n {
	case 0, 1, 2, 3, 10, 11, 22:
		result.Value = n
		result.Known = true
	}
	return result
}

// 列名は固定SELECTのメタデータ。未命名列にドライバが付ける名前を予測しない。
var t12DName = regexp.MustCompile(`^[^\x00-\x1f\x7f]{0,128}$`)
var t12DType = regexp.MustCompile(`^[A-Za-z0-9_.*\[\]{} ]{0,40}$`)

func t12DRead(rows t12DRows) (raw t12DRaw, err error) {
	raw.RowsErr, raw.Close = "未取得", "未実施"
	defer func() {
		if rows.Err() != nil {
			raw.RowsErr = "異常"
			if err == nil {
				err = errors.New("Rows.Err")
			}
		} else {
			raw.RowsErr = "正常"
		}
		if closeErr := rows.Close(); closeErr != nil {
			raw.Close = "異常"
			if err == nil {
				err = errors.New("Rows.Close")
			}
		} else {
			raw.Close = "正常"
		}
	}()
	names, e := rows.Columns()
	if e != nil || len(names) == 0 || len(names) > 8 {
		return raw, errors.New("列情報")
	}
	types, e := rows.ColumnTypes()
	if e != nil || len(types) != len(names) {
		return raw, errors.New("ColumnTypes")
	}
	for i, ct := range types {
		st := ""
		if ct.ScanType() != nil {
			st = ct.ScanType().String()
		}
		if !t12DName.MatchString(names[i]) || names[i] != ct.Name() || !t12DType.MatchString(st) || !t12DType.MatchString(ct.DatabaseTypeName()) {
			return raw, errors.New("未確認の列メタデータ")
		}
		col := t12DColumn{Position: i + 1, Name: names[i], DBType: ct.DatabaseTypeName(), ScanType: st}
		if n, ok := ct.Nullable(); ok {
			col.Nullable = &n
		}
		if n, ok := ct.Length(); ok {
			col.Length = &n
		}
		if p, s, ok := ct.DecimalSize(); ok {
			col.Precision, col.Scale = &p, &s
		}
		raw.Columns = append(raw.Columns, col)
	}
	raw.Rows = [][]t12DValue{}
	for rows.Next() {
		if len(raw.Rows) > 0 {
			raw.ExtraRow = true
			return raw, errors.New("追加行")
		}
		values, dest := make([]any, len(names)), make([]any, len(names))
		for i := range values {
			dest[i] = &values[i]
		}
		if rows.Scan(dest...) != nil {
			return raw, errors.New("Scan")
		}
		line := make([]t12DValue, len(names))
		for i, v := range values {
			line[i] = t12DValueOf(v)
		}
		raw.Rows = append(raw.Rows, line)
	}
	if rows.Err() != nil {
		return raw, errors.New("Rows.Err")
	}
	if rows.NextResultSet() {
		raw.ExtraSet = true
		return raw, errors.New("追加結果セット")
	}
	return raw, nil
}

func t12DQuery(ctx context.Context, conn *sql.Conn, q string, args []any) (t12DRaw, error) {
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return t12DRaw{RowsErr: "未取得", Close: "未実施"}, errors.New("Query")
	}
	return t12DRead(rows)
}

type t12DComparison struct {
	ColumnCount, Aliases, RowCount, PositionValues bool
	DuplicateNames                                 bool
	EarlierSameNamePositions                       []int
}

func t12DCompare(c t12DCase, r t12DRaw) (t12DComparison, []any) {
	m := t12DComparison{ColumnCount: len(c.Columns) == len(r.Columns), RowCount: len(c.Rows) == len(r.Rows)}
	m.Aliases, m.PositionValues = m.ColumnCount, m.RowCount && m.ColumnCount
	last := map[string]int{}
	for i, col := range r.Columns {
		if i >= len(c.Columns) || (c.Columns[i] != nil && *c.Columns[i] != col.Name) {
			m.Aliases = false
		}
		if prev, ok := last[col.Name]; ok {
			m.DuplicateNames = true
			if len(r.Rows) > 0 {
				m.EarlierSameNamePositions = append(m.EarlierSameNamePositions, prev+1)
			}
		}
		last[col.Name] = i
	}
	projected := []any{}
	for i, line := range r.Rows {
		row := map[string]any{}
		if i >= len(c.Rows) || len(line) != len(r.Columns) || len(line) != len(c.Rows[i]) {
			m.PositionValues = false
		}
		for j, v := range line {
			if !v.Known || i >= len(c.Rows) || j >= len(c.Rows[i]) || !reflect.DeepEqual(v.Value, c.Rows[i][j]) {
				m.PositionValues = false
			}
			if j < len(r.Columns) {
				row[r.Columns[j].Name] = v.Value
			}
		}
		projected = append(projected, row)
	}
	return m, projected
}

type t12DRoute struct {
	Name                                                string
	ConfirmedLostPositions                              []int
	OutputSchema                                        map[string]any
	Rows                                                any
	ShapeMatch, ValuesMatch, SchemaChecked, SchemaMatch bool
}

// 固定合成値だけを記録する。数値文字列も型の相違として判定できる。
func t12DSafeBody(v any) bool {
	if v == nil {
		return true
	}
	rows, ok := v.([]any)
	if !ok || len(rows) > 2 {
		return false
	}
	for _, item := range rows {
		row, ok := item.(map[string]any)
		if !ok || len(row) > 8 {
			return false
		}
		for k, value := range row {
			if !t12DName.MatchString(k) || !t12DValueOf(value).Known {
				return false
			}
		}
	}
	return true
}

func t12DJSON(value any) string { b, _ := json.Marshal(value); return string(b) }

// stdioは1行全体を消費する。大きなtools/listで改行だけがパイプに残るのを防ぐ。
func t12DClient(t *testing.T, ctx context.Context, s *APIConfigSnapshot, name string) (func(string) (map[string]any, error), error) {
	var exchange func(string, bool) ([]byte, error)
	if name == "proj_stdio" {
		client, server := net.Pipe()
		done := make(chan error, 1)
		go func() {
			err := serveMCPStdio(server, server, s, name, s.Definitions[name])
			server.Close()
			done <- err
		}()
		t.Cleanup(func() {
			client.Close()
			if <-done != nil {
				t.Error("stdio終了")
			}
		})
		reader := bufio.NewReader(client)
		exchange = func(body string, notification bool) ([]byte, error) {
			deadline := time.Now().Add(10 * time.Second)
			if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
				deadline = end
			}
			if ctx.Err() != nil || client.SetDeadline(deadline) != nil {
				return nil, errors.New("stdio期限")
			}
			if _, err := fmt.Fprintln(client, body); err != nil {
				return nil, errors.New("stdio送信")
			}
			if notification {
				return nil, nil
			}
			raw, err := reader.ReadBytes('\n')
			if err != nil {
				return nil, errors.New("stdio受信")
			}
			return raw, nil
		}
	} else {
		exchange = func(body string, _ bool) ([]byte, error) {
			if ctx.Err() != nil {
				return nil, errors.New("MCP期限")
			}
			req := httptest.NewRequest("POST", "/"+name, strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Origin", "https://client.example")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
			w := httptest.NewRecorder()
			handleMCPRequestWithSnapshot(s, w, req, name, s.Definitions[name])
			if w.Code != 200 {
				return nil, errors.New("MCP HTTP状態")
			}
			return w.Body.Bytes(), nil
		}
	}
	send := func(body string) (map[string]any, error) {
		raw, e := exchange(body, false)
		if e != nil {
			return nil, e
		}
		var request, response map[string]any
		if json.Unmarshal([]byte(body), &request) != nil || json.Unmarshal(raw, &response) != nil || len(response) != 3 || response["jsonrpc"] != "2.0" || response["id"] != request["id"] {
			return nil, errors.New("MCP応答外形")
		}
		result, ok := response["result"].(map[string]any)
		if !ok {
			return nil, errors.New("MCP結果")
		}
		return result, nil
	}
	if name == "proj_stdio" {
		init, e := send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"T12-D","version":"1"}}}`)
		if e != nil || init["protocolVersion"] != mcpProtocolVersion20251125 {
			return nil, errors.New("stdio初期化")
		}
		if _, e = exchange(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, true); e != nil {
			return nil, e
		}
	}
	return send, nil
}

func t12DRoutes(t *testing.T, ctx context.Context, s *APIConfigSnapshot, c t12DCase, sqlSchema map[string]any, want []any, save func(t12DRoute)) error {
	t.Helper()
	params := map[string]any{"target": c.API, "args": c.Params}
	check := func(name string, rows any, shape bool, schema map[string]any, body any, direct bool) error {
		r := t12DRoute{Name: name, ShapeMatch: shape, OutputSchema: schema}
		if !t12DSafeBody(rows) {
			save(r)
			return errors.New("公開結果の型・値範囲")
		}
		r.Rows = rows
		r.ValuesMatch = reflect.DeepEqual(rows, want)
		if direct && len(want) == 0 {
			r.ValuesMatch = rows == nil
		}
		if schema != nil {
			r.SchemaChecked = true
			r.SchemaMatch = validateJSONSchemaValue(schema, body) == nil
		}
		save(r)
		if !shape || !r.ValuesMatch {
			return errors.New("公開応答の形・列・位置値")
		}
		return nil
	}
	for _, route := range []string{"HTTP", "JSON-RPC", "内部API", "nyanCallMe", "nyanRunSQL", "MCP HTTP", "MCP stdio"} {
		if ctx.Err() != nil {
			return errors.New("要求期限")
		}
		switch route {
		case "HTTP", "JSON-RPC", "内部API":
			var body map[string]any
			shape := true
			if route == "内部API" {
				result, err := executeAPIInExecution(ctx, s, c.API, decodeTestJSONObject(t, []byte(t12DJSON(c.Params))), nil)
				if err != nil || result.Status != 200 || json.Unmarshal([]byte(result.Body), &body) != nil {
					return errors.New("内部API応答")
				}
			} else {
				path, payload := "/"+c.API, t12DJSON(c.Params)
				if route == "JSON-RPC" {
					path = "/nyan-rpc"
					payload = t12DJSON(map[string]any{"jsonrpc": "2.0", "id": 1, "method": c.API, "params": c.Params})
				}
				req := httptest.NewRequest("POST", path, strings.NewReader(payload)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				if route == "HTTP" {
					handleRequestWithSnapshot(s, w, req)
				} else {
					handleJSONRPCWithSnapshot(s, w, req)
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
					return errors.New("HTTP系応答")
				}
				if route == "JSON-RPC" {
					shape = len(body) == 3 && body["jsonrpc"] == "2.0" && body["id"] == float64(1)
					body, _ = body["result"].(map[string]any)
				}
			}
			expectedSize := 3
			if route == "JSON-RPC" {
				expectedSize = 2
			}
			rows, ok := body["result"]
			shape = shape && ok && body["success"] == true && len(body) == expectedSize && (route == "JSON-RPC" || body["status"] == float64(200))
			schema := sqlSchema
			if route == "JSON-RPC" {
				schema = nil
			}
			if err := check(route, rows, shape, schema, body, false); err != nil {
				return err
			}
		case "nyanCallMe", "nyanRunSQL":
			direct := route == "nyanRunSQL"
			tool := "via_api"
			if direct {
				tool = "via_sql"
			}
			raw, err := runScriptInExecution(ctx, s, []string{s.Definitions[tool].Script}, decodeTestJSONObject(t, []byte(t12DJSON(params))), APIRuntimeConfig{}, false, nil)
			var body map[string]any
			if err != nil || json.Unmarshal([]byte(raw), &body) != nil {
				return errors.New("JS応答")
			}
			rows, ok := body["rows"]
			if err := check(route, rows, ok && len(body) == 1, nil, body, direct); err != nil {
				return err
			}
		case "MCP HTTP", "MCP stdio":
			server := "proj_http"
			if route == "MCP stdio" {
				server = "proj_stdio"
			}
			send, err := t12DClient(t, ctx, s, server)
			if err != nil {
				return err
			}
			list, err := send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
			if err != nil {
				return err
			}
			tools, ok := list["tools"].([]any)
			if !ok || len(tools) != 2 {
				return errors.New("MCP一覧")
			}
			seen := map[string]bool{}
			for _, item := range tools {
				tool, _ := item.(map[string]any)
				name, _ := tool["name"].(string)
				out, _ := tool["outputSchema"].(map[string]any)
				in, _ := tool["inputSchema"].(map[string]any)
				if (name != "via_api" && name != "via_sql") || seen[name] || out == nil || in == nil || validateJSONSchemaValue(in, params) != nil {
					return errors.New("MCP公開定義")
				}
				seen[name] = true
				call := map[string]any{"jsonrpc": "2.0", "id": 2 + len(seen), "method": "tools/call", "params": map[string]any{"name": name, "arguments": params}}
				reply, err := send(t12DJSON(call))
				if err != nil {
					return err
				}
				body, ok := reply["structuredContent"].(map[string]any)
				blocks, _ := reply["content"].([]any)
				if !ok || len(blocks) != 1 || (reply["isError"] != nil && reply["isError"] != false) {
					return errors.New("MCP応答")
				}
				block, _ := blocks[0].(map[string]any)
				text, _ := block["text"].(string)
				var other map[string]any
				rows, has := body["rows"]
				shape := has && len(body) == 1 && block["type"] == "text" && json.Unmarshal([]byte(text), &other) == nil && reflect.DeepEqual(body, other)
				if err := check(route+"/"+name, rows, shape, out, body, name == "via_sql"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// 計測ドライバだけで観測できる引数型。実DBの記録は専有接続に渡した型まで。
type t12DBinding struct {
	Route     string
	Arguments []t12DValue
}
type t12DProbe struct {
	*r06Connector
	calls    []t12DBinding
	query    string
	badQuery bool
}

func (p *t12DProbe) Connect(ctx context.Context) (driver.Conn, error) {
	c, e := p.r06Connector.Connect(ctx)
	if e != nil {
		return nil, e
	}
	return &t12DProbeConn{c.(*r06Conn), p}, nil
}

type t12DProbeConn struct {
	*r06Conn
	recorder *t12DProbe
}

func (c *t12DProbeConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	p := c.recorder
	if strings.Join(strings.Fields(q), " ") != strings.Join(strings.Fields(p.query), " ") {
		p.badQuery = true
	}
	event := t12DBinding{Arguments: []t12DValue{}}
	for i, arg := range args {
		if arg.Ordinal != i+1 || arg.Name != "" {
			p.badQuery = true
		}
		event.Arguments = append(event.Arguments, t12DValueOf(arg.Value))
	}
	p.calls = append(p.calls, event)
	return c.r06Conn.QueryContext(ctx, q, args)
}

type t12DRecord struct {
	ProbeBindings             []t12DBinding `json:",omitempty"`
	Case                      t12DCase
	Prepared                  string
	Arguments                 []t12DValue
	InputSchema, OutputSchema map[string]any
	InputMatch                bool
	Raw                       t12DRaw
	Comparison                t12DComparison
	Routes                    []t12DRoute
	Findings                  []string
}

func t12DRun(t *testing.T, ctx context.Context, conn *sql.Conn, s *APIConfigSnapshot, record *t12DRecord) error {
	c := record.Case
	def := s.Definitions[c.API]
	if len(def.SQL) != 1 {
		return errors.New("SQL定義")
	}
	data, err := os.ReadFile(def.SQL[0])
	if err != nil {
		return errors.New("SQL読取り")
	}
	q, args, returns, err := prepareSQLExecution(processConditionals(processWhereBlock(string(data), c.Params), c.Params), c.Params)
	normalize := func(x string) string { return strings.Join(strings.Fields(x), " ") }
	if err != nil || !returns || normalize(q) != normalize(c.Query) || len(args) != len(c.Args) {
		return errors.New("変換SQL・引数数")
	}
	record.Prepared = strings.TrimSpace(q)
	record.Arguments = []t12DValue{}
	for i, v := range args {
		if !reflect.DeepEqual(v, c.Args[i]) {
			return errors.New("引数型・順序・値")
		}
		record.Arguments = append(record.Arguments, t12DValueOf(v))
	}
	detail := t12Detail(t, s, c.API)
	record.InputSchema, _ = detail["inputSchema"].(map[string]any)
	record.OutputSchema, _ = detail["outputSchema"].(map[string]any)
	if record.InputSchema == nil || record.OutputSchema == nil {
		return errors.New("公開定義")
	}
	record.InputMatch = validateJSONSchemaValue(record.InputSchema, c.Params) == nil
	if !record.InputMatch {
		record.Findings = append(record.Findings, "入力スキーマ不適合")
	}
	record.Raw, err = t12DQuery(ctx, conn, q, args)
	if err != nil {
		return err
	}
	match, projected := t12DCompare(c, record.Raw)
	record.Comparison = match
	if !match.ColumnCount || !match.Aliases || !match.RowCount || !match.PositionValues {
		return errors.New("変換前の列・行・位置値")
	}
	return t12DRoutes(t, ctx, s, c, record.OutputSchema, projected, func(r t12DRoute) {
		if r.ShapeMatch && r.ValuesMatch && len(match.EarlierSameNamePositions) > 0 {
			r.ConfirmedLostPositions = match.EarlierSameNamePositions
			if r.Name == "HTTP" {
				record.Findings = append(record.Findings, "同名列による値欠落")
			}
		}
		record.Routes = append(record.Routes, r)
		if r.SchemaChecked && !r.SchemaMatch {
			record.Findings = append(record.Findings, r.Name+"出力スキーマ不適合")
		}
	})
}

func t12DMock(c t12DCase, p *r06Connector) {
	p.row = nil
	p.meta = make([]r06Meta, len(c.Columns))
	p.columns = make([]string, len(c.Columns))
	for i, name := range c.Columns {
		if name != nil {
			p.columns[i] = *name
		}
		p.meta[i].name = "INT"
	}
	if len(c.Rows) > 0 {
		p.row = make([]driver.Value, len(c.Rows[0]))
		for i, v := range c.Rows[0] {
			if v != nil {
				p.row[i] = int64(v.(float64))
			}
		}
	}
}

func t12DEmit(kind string, data any) {
	fmt.Println("T12D_RECORD " + t12DJSON(map[string]any{"kind": kind, "data": data}))
}

func TestT12DProjectionOffline(t *testing.T) {
	resetJavascriptInclude(t)
	p := &r06Connector{}
	recorder := &t12DProbe{r06Connector: p}
	pool := sql.OpenDB(recorder)
	pool.SetMaxOpenConns(2)
	old, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() {
		db, dbType = old, oldType
		inUse := pool.Stats().InUse
		if err := pool.Close(); inUse != 0 || err != nil {
			t.Error("計測プール解放")
		}
	})
	s, cases := t12DFixtures(t)
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			if os.Getenv("NYANQL_T12D_MODE") == "offline-report" {
				t12DEmit("begin", c.ID)
			}
			recorder.calls = nil
			recorder.query = c.Query
			recorder.badQuery = false
			t12DMock(c, p)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			record := t12DRecord{Case: c}
			if os.Getenv("NYANQL_T12D_MODE") == "offline-report" {
				defer func() { t12DEmit("case", record) }()
			}
			calls, closed := p.calls, p.closed
			if err := t12DRun(t, ctx, conn, s, &record); err != nil {
				t.Fatalf("%s（取得済み経路%d）", err, len(record.Routes))
			}
			if len(record.Routes) != 9 || p.calls-calls != 10 || p.closed-closed != 10 || p.execCalls != 0 {
				t.Fatal("経路数・Query・Rows解放・Exec")
			}
			if recorder.badQuery || len(recorder.calls) != 10 {
				t.Fatal("経路別の変換SQL・引数順")
			}
			for i, binding := range recorder.calls {
				binding.Route = "位置観測"
				if i > 0 {
					binding.Route = record.Routes[i-1].Name
				}
				if len(binding.Arguments) != len(c.Args) {
					t.Fatal("経路別の引数数")
				}
				for j, arg := range binding.Arguments {
					if !arg.Known || !reflect.DeepEqual(arg.Value, c.Args[j]) {
						t.Fatal("経路別の引数値")
					}
				}
				record.ProbeBindings = append(record.ProbeBindings, binding)
			}
			expectedLoss := c.ID == "array_a-1_2_3" || c.ID == "array_b-1_2_3" || c.API == "same_name" || c.API == "expressions"
			schemaMismatch := (c.API == "array_a" || c.API == "array_b") && len(c.Columns) > 1
			if (len(record.Comparison.EarlierSameNamePositions) > 0) != expectedLoss || record.Routes[0].SchemaMatch == schemaMismatch || !record.InputMatch {
				t.Fatal("計測対照の欠落・公開スキーマの判定")
			}
			t.Logf("実列=%d 行=%d 欠落位置=%v 所見=%v", len(record.Raw.Columns), len(record.Raw.Rows), record.Comparison.EarlierSameNamePositions, record.Findings)
		})
	}
}

// 試験用専有接続と製品プールを同時に保持して接続予算と照合の順序を固定する。
type t12DIdentity struct {
	DBMatch, LoginMatch, ProductMatch bool
	SPID                              int
	Version, Edition                  string
	Compatibility                     int
	Encryption                        string
}

func t12DTarget(version, edition, name, login string, level, spid int) t12DIdentity {
	i := t12DIdentity{DBMatch: name == "nyanql_sqlserver_test", LoginMatch: login == "nyanql_probe_login", ProductMatch: version == "17.0.5065.9" && edition == "Standard Developer Edition (64-bit)" && level == 170, Encryption: "未観測"}
	if i.ProductMatch {
		i.Version = version
		i.Edition = edition
		i.Compatibility = level
	}
	if spid > 0 && spid <= 32767 {
		i.SPID = spid
	}
	return i
}
func t12DIdentityQuery(ctx context.Context, conn *sql.Conn) (t12DIdentity, error) {
	read := func(name string) (string, error) {
		b, e := os.ReadFile(filepath.Join("tools", "sqlserver-t01", name))
		return string(b), e
	}
	q, e := read("connection-info.sql")
	if e != nil {
		return t12DIdentity{}, errors.New("照合SQL")
	}
	var v, edition, n, login string
	var level, spid, permit int
	if conn.QueryRowContext(ctx, q).Scan(&v, &edition, &level, &n, &login, &spid, &permit) != nil {
		return t12DIdentity{}, errors.New("照合応答")
	}
	i := t12DTarget(v, edition, n, login, level, spid)
	if !i.DBMatch || !i.LoginMatch || !i.ProductMatch || i.SPID == 0 || (permit != 0 && permit != 1) {
		return i, errors.New("接続先不一致")
	}
	if permit == 1 {
		q, e = read("encryption.sql")
		var observed int
		var mode string
		if e != nil || conn.QueryRowContext(ctx, q).Scan(&observed, &mode) != nil || observed != spid || mode != "TRUE" {
			return i, errors.New("暗号化状態照合")
		}
		i.Encryption = "TRUE"
	}
	return i, nil
}

func TestT12DLiveProjection(t *testing.T) {
	if os.Getenv("NYANQL_T12D_MODE") != "reviewed-select" || !reflect.DeepEqual(os.Args[1:], []string{"-test.run=^TestT12DLiveProjection$", "-test.timeout=240s", "-test.v"}) {
		t.Skip("受理後の専用コマンドでのみ実施")
	}
	oldWriter := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(oldWriter)
	fail := func(reason string) { t12DEmit("failure", reason); t.Fatal("試験停止") }
	ctx, cancel := context.WithTimeout(context.Background(), 210*time.Second)
	defer cancel()
	s, cases := t12DFixtures(t)
	var password string
	input, e := io.ReadAll(io.LimitReader(os.Stdin, 8193))
	if e != nil || len(input) > 8192 || json.Unmarshal(input, &password) != nil || password == "" {
		fail("非表示入力")
	}
	home, e := os.UserHomeDir()
	if e != nil {
		fail("専用CA配置")
	}
	cfg := Config{DatabaseType: "sqlserver", DBHost: "127.0.0.1", DBPort: "11433", DBName: "nyanql_sqlserver_test", DBUsername: "nyanql_probe_login", DBPassword: password, DBCAFile: filepath.Join(home, ".config", "nyanql-probe", "ca.pem"), MaxOpenConnections: 2, MaxIdleConnections: 2}
	t12DEmit("phase", "接続・照合")
	pool, e := openSQLServer(cfg, 10*time.Second)
	if e != nil {
		fail("接続")
	}
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	defer func() {
		unused := pool.Stats().InUse == 0
		closed := pool.Close() == nil
		db, dbType = oldDB, oldType
		t12DEmit("pool", unused && closed)
		if !unused || !closed {
			t.Error("プール解放")
		}
	}()
	observer, e := pool.Conn(ctx)
	if e != nil {
		fail("観測接続")
	}
	defer func() {
		ok := observer.Close() == nil
		t12DEmit("observer_closed", ok)
		if !ok {
			t.Error("専有接続解放")
		}
	}()
	observed, e := t12DIdentityQuery(ctx, observer)
	t12DEmit("observer", observed)
	if e != nil {
		fail(e.Error())
	}
	product, e := pool.Conn(ctx)
	if e != nil {
		fail("製品接続")
	}
	observedProduct, e := t12DIdentityQuery(ctx, product)
	closed := product.Close() == nil
	t12DEmit("product", observedProduct)
	if e != nil {
		fail(e.Error())
	}
	if !closed || observed.SPID == observedProduct.SPID {
		fail("製品接続の独立性・返却")
	}
	for _, c := range cases {
		t12DEmit("begin", c.ID)
		if !t.Run(c.ID, func(t *testing.T) {
			local, stop := context.WithTimeout(ctx, 20*time.Second)
			defer stop()
			record := t12DRecord{Case: c}
			defer func() { t12DEmit("case", record) }()
			if e := t12DRun(t, local, observer, s, &record); e != nil {
				failCase := e.Error()
				t12DEmit("failure", failCase)
				t.Fatal("ケース停止")
			}
			if local.Err() != nil {
				t12DEmit("failure", "ケース期限")
				t.Fatal("期限")
			}
		}) {
			return
		}
	}
	t12DEmit("finished", len(cases))
}

type t12DFaultRows struct {
	t12DRows
	fault string
}

func (f t12DFaultRows) Scan(a ...any) error {
	if f.fault == "Scan" {
		return errors.New("synthetic")
	}
	return f.t12DRows.Scan(a...)
}
func (f t12DFaultRows) Err() error {
	if f.fault == "Rows.Err" {
		return errors.New("synthetic")
	}
	return f.t12DRows.Err()
}
func (f t12DFaultRows) NextResultSet() bool {
	return f.fault == "追加結果セット" || f.t12DRows.NextResultSet()
}
func (f t12DFaultRows) Close() error {
	err := f.t12DRows.Close()
	if f.fault == "Rows.Close" {
		return errors.New("synthetic")
	}
	return err
}

func TestT12DReadControls(t *testing.T) {
	pool, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := context.Background()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, fault := range []string{"Scan", "Rows.Err", "追加結果セット", "Rows.Close"} {
		rows, e := conn.QueryContext(ctx, "SELECT 11 AS actual")
		if e != nil {
			t.Fatal(e)
		}
		raw, e := t12DRead(t12DFaultRows{rows, fault})
		if e == nil || e.Error() != fault || raw.Close == "未実施" {
			t.Fatal(fault)
		}
	}
	for _, query := range []string{"bad syntax", "SELECT 11 AS actual UNION ALL SELECT 22"} {
		if _, e := t12DQuery(ctx, conn, query, nil); e == nil {
			t.Fatal("Query異常・追加行")
		}
	}
	cancelled, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if _, e := t12DQuery(cancelled, conn, "SELECT 11 AS actual", nil); e == nil {
		t.Fatal("期限超過")
	}
	// SQLiteでも実ドライバの位置列と製品の共通RowsToJSONを別々に読む。
	old := dbType
	dbType = "sqlite"
	defer func() { dbType = old }()
	for _, tc := range []struct {
		query string
		cols  []string
		json  string
	}{
		{"SELECT 11 AS actual,22 AS actual", []string{"actual", "actual"}, `[{"actual":22}]`},
		{"SELECT 10+1,20+2", []string{"10+1", "20+2"}, `[{"10+1":11,"20+2":22}]`},
		{"SELECT 11 AS first_col,22 AS second_col", []string{"first_col", "second_col"}, `[{"first_col":11,"second_col":22}]`},
	} {
		raw, e := t12DQuery(ctx, conn, tc.query, nil)
		if e != nil {
			t.Fatal(e)
		}
		cols, values, e := t12OrderedProjection(ctx, conn, tc.query, nil)
		if e != nil || !reflect.DeepEqual(cols, tc.cols) || !reflect.DeepEqual(values, []any{int64(11), int64(22)}) || len(raw.Rows) != 1 || len(raw.Columns) != 2 {
			t.Fatal("SQLite位置列")
		}
		rows, e := conn.QueryContext(ctx, tc.query)
		if e != nil {
			t.Fatal(e)
		}
		body, e := RowsToJSON(rows)
		closeErr := rows.Close()
		var got, want any
		if e != nil || closeErr != nil || json.Unmarshal(body, &got) != nil || json.Unmarshal([]byte(tc.json), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("SQLite公開行")
		}
	}
}

func TestT12DComparisonControls(t *testing.T) {
	s, cases := t12DFixtures(t)
	p := &r06Connector{}
	r08UseProbe(t, p)
	c := cases[2]
	for _, names := range [][]string{{"actual", "actual"}, {"", "actual"}, {"", ""}} {
		raw := t12DRaw{Columns: []t12DColumn{{Name: names[0]}, {Name: names[1]}}, Rows: [][]t12DValue{{t12DValueOf(1), t12DValueOf(2)}}}
		m, row := t12DCompare(c, raw)
		body := map[string]any{"status": 200, "success": true, "result": row}
		schema := t12Detail(t, s, c.API)["outputSchema"].(map[string]any)
		if !m.PositionValues || (len(m.EarlierSameNamePositions) == 1) != (names[0] == names[1]) || (validateJSONSchemaValue(schema, body) == nil) != (names[0] == "actual") {
			t.Fatal("欠落とスキーマを独立判定")
		}
	}
	for _, v := range []any{nil, "1", false, 22} {
		raw := t12DRaw{Columns: []t12DColumn{{Name: ""}, {Name: "actual"}}, Rows: [][]t12DValue{{t12DValueOf(v), t12DValueOf(2)}}}
		m, _ := t12DCompare(c, raw)
		if m.PositionValues {
			t.Fatal("値・型・NULL")
		}
	}
	for _, cols := range [][]t12DColumn{{{Name: "actual"}}, {{}, {Name: "actual"}, {}}, {{Name: "actual"}, {Name: "hit"}}} {
		m, _ := t12DCompare(c, t12DRaw{Columns: cols})
		if m.Aliases || m.RowCount {
			t.Fatal("列数・名前・行数")
		}
	}
	for _, i := range []t12DIdentity{t12DTarget("wrong", "e", "db", "l", 0, 1), t12DTarget("17.0.5065.9", "Standard Developer Edition (64-bit)", "nyanql_sqlserver_test", "nyanql_probe_login", 170, 32768)} {
		if i.DBMatch && i.LoginMatch && i.ProductMatch && i.SPID != 0 {
			t.Fatal("接続先誤受理")
		}
	}
}

func TestT12DStopsBeforeRoutes(t *testing.T) {
	probe := &r06Connector{}
	r08UseProbe(t, probe)
	s, cases := t12DFixtures(t)
	c := cases[2]
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, tc := range []struct {
		name    string
		changes func(*r06Connector)
	}{
		{"列不足", func(p *r06Connector) { p.columns = []string{"actual"}; p.row = []driver.Value{int64(2)} }},
		{"余分な列", func(p *r06Connector) { p.columns = append(p.columns, "hit"); p.row = append(p.row, int64(1)) }},
		{"列名の取違え", func(p *r06Connector) { p.columns = []string{"actual", "hit"} }},
		{"位置値の交換", func(p *r06Connector) { p.row[0], p.row[1] = p.row[1], p.row[0] }},
		{"値欠落・NULL", func(p *r06Connector) { p.row[0] = nil }},
		{"数値文字列", func(p *r06Connector) { p.row[0] = "1" }},
		{"1行から0行", func(p *r06Connector) { p.row = nil }},
		{"追加行", func(p *r06Connector) { p.extra = [][]driver.Value{p.row} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t12DMock(c, probe)
			tc.changes(probe)
			defer func() { probe.extra = nil }()
			record := t12DRecord{Case: c}
			before := probe.calls
			err := t12DRun(t, ctx, conn, s, &record)
			if err == nil || record.Raw.Close != "正常" || len(record.Routes) != 0 || probe.calls != before+1 || probe.execCalls != 0 {
				t.Fatal("位置観測の異常後に進行")
			}
		})
	}
	empty := cases[5]
	t12DMock(empty, probe)
	probe.row = []driver.Value{nil}
	rec := t12DRecord{Case: empty}
	if t12DRun(t, ctx, conn, s, &rec) == nil || rec.Comparison.RowCount || len(rec.Routes) != 0 {
		t.Fatal("0行から1行")
	}
	// 接続先の照合SQLだけを模擬ドライバへ渡す。名前の原文は照合結果に残さない。
	probe.columns = []string{"version", "edition", "level", "db", "login", "spid", "permit"}
	probe.row = []driver.Value{"17.0.5065.9", "Standard Developer Edition (64-bit)", int64(170), "対象外", "nyanql_probe_login", int64(52), int64(0)}
	before := probe.calls
	id, err := t12DIdentityQuery(ctx, conn)
	if err == nil || id.DBMatch || strings.Contains(t12DJSON(id), "対象外") || probe.calls != before+1 {
		t.Fatal("接続先不一致")
	}
	probe.row[3] = "nyanql_sqlserver_test"
	id, err = t12DIdentityQuery(ctx, conn)
	if err != nil || !id.DBMatch || !id.LoginMatch || !id.ProductMatch || id.SPID != 52 || id.Encryption != "未観測" {
		t.Fatal("接続先正常対照")
	}
}

// SQL Server用に変換されたSQLと固定ドライバの引数検査を通った値で、SQLiteの実際のSELECTを行う。
type t12CheckQuery struct {
	sql     string
	args    []driver.NamedValue
	columns []string
	values  [][]driver.Value
	closed  int
}

type t12CheckProbe struct {
	*r06Connector
	queries []*t12CheckQuery
}

func (p *t12CheckProbe) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := p.r06Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &t12CheckConn{conn.(*r06Conn), p}, nil
}

type t12CheckConn struct {
	*r06Conn
	probe *t12CheckProbe
}

func (c *t12CheckConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	call := &t12CheckQuery{sql: query, args: append([]driver.NamedValue(nil), args...)}
	c.probe.queries = append(c.probe.queries, call)
	rows, err := c.SQLiteConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	call.columns = append([]string(nil), rows.Columns()...)
	return &t12CheckRows{r06SQLiteIntRows{rows}, call}, nil
}

type t12CheckRows struct {
	r06SQLiteIntRows
	call *t12CheckQuery
}

func (r *t12CheckRows) Next(dst []driver.Value) error {
	err := r.Rows.Next(dst)
	if err == nil {
		r.call.values = append(r.call.values, append([]driver.Value(nil), dst...))
	}
	return err
}

func (r *t12CheckRows) Close() error {
	err := r.Rows.Close()
	if err == nil {
		r.call.closed++
	}
	return err
}

func TestT12CheckSQL(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.db")
	fixture, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fixture.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := fixture.Exec("CREATE TABLE policy(input_ok INT, output_ok INT); INSERT INTO policy VALUES(1,1)"); err != nil {
		t.Fatal(err)
	}

	probe := &t12CheckProbe{r06Connector: &r06Connector{sqlitePath: (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String()}}
	pool := sql.OpenDB(probe)
	pool.SetMaxOpenConns(1)
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() {
		db, dbType = oldDB, oldType
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})

	writeTestFile(t, filepath.Join(dir, "api.json"), `{"checked":{"sql":["business.sql"],"paramCheck":"input.js","outCheck":"output.js"}}`)
	writeTestFile(t, filepath.Join(dir, "input.sql"), `SELECT input_ok AS allowed FROM policy WHERE /*tag*/'x' = 'entry' AND /*ticket*/0 = 17`)
	writeTestFile(t, filepath.Join(dir, "business.sql"), `SELECT CAST(/*base*/0 AS INT) + CAST(/*increment*/0 AS INT) AS display_id`)
	writeTestFile(t, filepath.Join(dir, "output.sql"), `SELECT output_ok AS publish FROM policy WHERE /*seen*/0 IN (107,108) AND /*channel*/'x' = 'web'`)
	writeTestFile(t, filepath.Join(dir, "input.js"), `
const rows = nyanRunSQL("./input.sql", {tag: nyanAllParams.tag, ticket: nyanAllParams.ticket});
if (!Array.isArray(rows) || rows.length !== 1 || ![0,1].includes(rows[0].allowed)) throw new Error("入力検査の行または型");
rows[0].allowed === 1 ? {success:true,status:200,result:"input-ok"} : {success:false,status:403,error:"input-denied"};`)
	writeTestFile(t, filepath.Join(dir, "output.js"), `
const business = JSON.parse(nyanAllParams.nyan_output.body).result;
if (!Array.isArray(business) || business.length !== 1 || !Number.isInteger(business[0].display_id)) throw new Error("業務結果の行または型");
const rows = nyanRunSQL("./output.sql", {seen: business[0].display_id, channel: nyanAllParams.channel});
if (!Array.isArray(rows) || rows.length !== 1 || ![0,1].includes(rows[0].publish)) throw new Error("出力検査の行または型");
rows[0].publish === 1 ? {success:true,status:200} : {success:false,status:409,error:"output-denied"};`)
	cfg, err := loadAPIConfigFile(filepath.Join(dir, "api.json"))
	if err != nil {
		t.Fatal(err)
	}

	const (
		inputSQL  = "SELECT input_ok AS allowed FROM policy WHERE @p1 = 'entry' AND @p2 = 17"
		bodySQL   = "SELECT CAST(@p1 AS INT) + CAST(@p2 AS INT) AS display_id"
		outputSQL = "SELECT output_ok AS publish FROM policy WHERE @p1 IN (107,108) AND @p2 = 'web'"
		allowed   = `{"success":true,"status":200,"result":[{"display_id":107}]}`
	)
	for _, tc := range []struct {
		name                    string
		inputOK, outputOK, base int
		checkOnly               bool
		queries, status         int
		body                    string
	}{
		{"allow", 1, 1, 7, false, 3, 200, allowed},
		{"input_denied", 0, 1, 7, false, 1, 403, `{"success":false,"status":403,"error":"input-denied"}`},
		{"recover_input", 1, 1, 7, false, 3, 200, allowed},
		{"output_denied", 1, 0, 7, false, 3, 409, `{"success":false,"status":409,"error":"output-denied"}`},
		{"recover_output", 1, 1, 8, false, 3, 200, `{"success":true,"status":200,"result":[{"display_id":108}]}`},
		{"check_only", 1, 0, 7, true, 1, 200, `{"success":true,"status":200,"result":"input-ok"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 同じHTTP入力に対し、別接続で用意した判定行だけを変えて許可と拒否を比較する。
			if _, err := fixture.Exec("UPDATE policy SET input_ok=?, output_ok=?", tc.inputOK, tc.outputOK); err != nil {
				t.Fatal(err)
			}
			params := map[string]any{"tag": "entry", "ticket": 17, "base": tc.base, "increment": 100, "channel": "web"}
			if tc.checkOnly {
				params["nyan_mode"] = "checkOnly"
			}
			body, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/checked", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			probe.queries = nil
			handleRequestWithSnapshot(cfg.Snapshot, res, req)

			if len(probe.queries) != tc.queries || probe.execCalls != 0 {
				t.Fatalf("Query=%d（期待%d）, Exec=%d（期待0）", len(probe.queries), tc.queries, probe.execCalls)
			}
			want := []struct {
				sql           string
				first, second any
				column        string
				value         int
			}{
				{inputSQL, "entry", int64(17), "allowed", tc.inputOK},
				{bodySQL, float64(tc.base), float64(100), "display_id", tc.base + 100},
				{outputSQL, int64(tc.base + 100), "web", "publish", tc.outputOK},
			}
			for i, got := range probe.queries {
				step := want[i]
				args := []driver.NamedValue{{Ordinal: 1, Value: step.first}, {Ordinal: 2, Value: step.second}}
				if got.sql != step.sql || !reflect.DeepEqual(got.args, args) || got.closed != 1 {
					t.Fatalf("Query %d: SQL=%q 引数=%#v (%T, %Tを期待) Rows解放=%d、期待SQL=%q 引数=%#v", i+1, got.sql, got.args, step.first, step.second, got.closed, step.sql, args)
				}
				if !reflect.DeepEqual(got.columns, []string{step.column}) || !reflect.DeepEqual(got.values, [][]driver.Value{{int64(step.value)}}) {
					t.Fatalf("Query %d の返却列=%v 行=%#v、期待列=%s 値=%d (int64)", i+1, got.columns, got.values, step.column, step.value)
				}
			}
			if stats := pool.Stats(); stats.InUse != 0 || stats.Idle != 1 {
				t.Fatalf("要求終了時に接続未返却: %+v", stats)
			}
			if tc.status >= 400 && bytes.Contains(res.Body.Bytes(), []byte("display_id")) {
				t.Fatalf("HTTP=%d JSON=%s に非公開の業務結果が混入", res.Code, res.Body.Bytes())
			}
			got := decodeTestJSONObject(t, res.Body.Bytes())
			if res.Code != tc.status || !reflect.DeepEqual(got, decodeTestJSONObject(t, []byte(tc.body))) {
				t.Fatalf("HTTP=%d JSON=%s、期待HTTP=%d JSON=%s", res.Code, res.Body.Bytes(), tc.status, tc.body)
			}
			t.Logf("Query=%d Exec=0 Rows解放=%d 接続使用中=0 HTTP=%d JSON=%s", tc.queries, tc.queries, res.Code, res.Body.Bytes())
		})
	}
}

// T12-D。製品のドライバ境界を計測する。検算用のSQLite接続はこのドライバを通らない。
type t12BackgroundProbe struct {
	*t12CheckProbe
	events    []string
	writeSQL  string
	writeArgs []driver.NamedValue
	failPush  bool
}

func (p *t12BackgroundProbe) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := p.t12CheckProbe.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &t12BackgroundConn{c.(*t12CheckConn), p}, nil
}

type t12BackgroundConn struct {
	*t12CheckConn
	probe *t12BackgroundProbe
}

func (c *t12BackgroundConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.SQLiteConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.probe.events = append(c.probe.events, "begin")
	return &t12BackgroundTx{tx, c.probe}, nil
}

type t12BackgroundTx struct {
	driver.Tx
	probe *t12BackgroundProbe
}

func (tx *t12BackgroundTx) Commit() error {
	tx.probe.events = append(tx.probe.events, "commit-start")
	err := tx.Tx.Commit()
	if err == nil {
		tx.probe.events = append(tx.probe.events, "commit-ok")
	}
	return err
}

func (tx *t12BackgroundTx) Rollback() error {
	err := tx.Tx.Rollback()
	if err == nil {
		tx.probe.events = append(tx.probe.events, "rollback-ok")
	}
	return err
}

const t12ChildInsert = "INSERT INTO notices(id,amount) VALUES(@p1,@p2)"
const t12ChildPush = "SELECT amount FROM notices WHERE amount=@p1 AND id=@p2"
const t12ScheduledSelect = "SELECT CAST(@p1 AS INT) AS item WHERE @p2='daily' AND @p3='cron'"

func (c *t12BackgroundConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	p := c.probe
	p.events = append(p.events, "exec")
	p.writeSQL = query
	p.writeArgs = append([]driver.NamedValue(nil), args...)
	result, err := c.r06Conn.ExecContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return &t12BackgroundResult{result, p}, nil
}

type t12BackgroundResult struct {
	driver.Result
	probe *t12BackgroundProbe
}

func (r *t12BackgroundResult) RowsAffected() (int64, error) {
	n, err := r.Result.RowsAffected()
	if err == nil {
		r.probe.events = append(r.probe.events, fmt.Sprintf("affected=%d", n))
	}
	return n, err
}

func (c *t12BackgroundConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	p := c.probe
	p.events = append(p.events, "query")
	if p.failPush && query == t12ChildPush {
		p.queries = append(p.queries, &t12CheckQuery{sql: query, args: append([]driver.NamedValue(nil), args...)})
		p.events = append(p.events, "push-error")
		return nil, errors.New("T12 Push先の合成Query失敗")
	}
	return c.t12CheckConn.QueryContext(ctx, query, args)
}

func t12BackgroundPool(t *testing.T, path string) *t12BackgroundProbe {
	t.Helper()
	p := &t12BackgroundProbe{t12CheckProbe: &t12CheckProbe{r06Connector: &r06Connector{sqlitePath: path}}}
	pool := sql.OpenDB(p)
	pool.SetMaxOpenConns(1)
	oldDB, oldType := db, dbType
	db, dbType = pool, "sqlserver"
	t.Cleanup(func() {
		db, dbType = oldDB, oldType
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func t12BackgroundArgs(values ...any) []driver.NamedValue {
	args := make([]driver.NamedValue, len(values))
	for i, v := range values {
		args[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return args
}

func t12BackgroundQuery(t *testing.T, call *t12CheckQuery, sqlText string, args []driver.NamedValue, column string, value int) {
	t.Helper()
	if call.sql != sqlText || !reflect.DeepEqual(call.args, args) {
		t.Fatalf("QueryのSQL・引数: %q %#v、期待 %q %#v", call.sql, call.args, sqlText, args)
	}
	if column == "" {
		if call.closed != 0 || len(call.values) != 0 || len(call.columns) != 0 {
			t.Fatal("失敗QueryにRowsあり")
		}
		return
	}
	if call.closed != 1 || !reflect.DeepEqual(call.columns, []string{column}) || !reflect.DeepEqual(call.values, [][]driver.Value{{int64(value)}}) {
		t.Fatalf("Queryの返却行・解放: 列=%v 行=%#v 解放=%d、期待 %s=%d 解放1", call.columns, call.values, call.closed, column, value)
	}
}

func TestT12PushSQLAfterCommit(t *testing.T) {
	resetJavascriptInclude(t)
	oldHub := hub
	hub = NewHub()
	t.Cleanup(func() { hub = oldHub })
	dir := t.TempDir()
	path := filepath.Join(dir, "notices.db")
	observer, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	if _, err := observer.Exec("CREATE TABLE notices(id INTEGER PRIMARY KEY,amount INT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	p := t12BackgroundPool(t, path)
	writeTestFile(t, filepath.Join(dir, "api.json"), `{
"parent":{"script":"parent.js","push":"parent_event"},
"child":{"script":"child.js","push":"child_event"},
"child_event":{"sql":["notice.sql"]},
"parent_event":{"script":"parent_event.js"}}`)
	writeTestFile(t, filepath.Join(dir, "insert.sql"), "INSERT INTO notices(id,amount) VALUES(/*id*/0,/*amount*/0)")
	writeTestFile(t, filepath.Join(dir, "notice.sql"), "SELECT amount FROM notices WHERE amount=/*amount*/0 AND id=/*id*/0")
	writeTestFile(t, filepath.Join(dir, "child.js"), `
const r = nyanRunSQL("./insert.sql", {id:nyanAllParams.id,amount:nyanAllParams.amount});
if(r.rowsAffected !== 1) throw new Error("子の更新件数");
({success:true,status:200,result:r.rowsAffected});`)
	writeTestFile(t, filepath.Join(dir, "parent.js"), `
const id = nyanAllParams.id + 100, amount = nyanAllParams.amount + 700;
const child = nyanCallMe({api:"child",id,amount});
if(child.success !== true || child.status !== 200 || child.result !== 1) throw new Error("子のPush予約条件");
nyanWriteTextFile("./child-returned", String(id));
if (nyanAllParams.mode === "rollback") throw new Error("parent-rollback");
({success:nyanAllParams.mode !== "business-failure",status:200,result:nyanAllParams.id});`)
	writeTestFile(t, filepath.Join(dir, "parent_event.js"), `nyanWriteTextFile("./parent-events", nyanGetFile("./parent-events") + String(nyanAllParams.id) + ","); ({ok:true});`)
	writeTestFile(t, filepath.Join(dir, "parent-events"), "")
	cfg := loadTestAPIConfig(t, filepath.Join(dir, "api.json"))
	var committed [][2]int
	parentEvents := ""
	for _, tc := range []struct {
		name, mode            string
		input                 int
		childPush, parentPush bool
	}{
		{"P01", "commit", 1, true, true}, {"P02", "rollback", 2, false, false}, {"recover", "commit", 3, true, true},
		{"P03", "business-failure", 4, true, false}, {"P04", "push-error", 5, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			id, amount := 100+tc.input, 710+tc.input
			p.events, p.queries, p.execCalls = nil, nil, 0
			p.failPush = tc.mode == "push-error"
			body := fmt.Sprintf(`{"mode":%q,"id":%d,"amount":%d}`, tc.mode, tc.input, 10+tc.input)
			req := httptest.NewRequest(http.MethodPost, "/parent", strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			handleRequestWithSnapshot(cfg.Snapshot, res, req)
			wantEvents := []string{"begin", "exec", "affected=1"}
			if tc.childPush {
				wantEvents = append(wantEvents, "commit-start", "commit-ok", "query")
				committed = append(committed, [2]int{id, amount})
			} else {
				wantEvents = append(wantEvents, "rollback-ok")
			}
			if p.failPush {
				wantEvents = append(wantEvents, "push-error")
			}
			if !reflect.DeepEqual(p.events, wantEvents) || p.execCalls != 1 {
				t.Fatalf("Tx・SQL順序=%v、期待%v Exec=%d", p.events, wantEvents, p.execCalls)
			}
			if p.writeSQL != t12ChildInsert || !reflect.DeepEqual(p.writeArgs, t12BackgroundArgs(int64(id), int64(amount))) {
				t.Fatalf("子の書込みSQL・引数: %q %#v", p.writeSQL, p.writeArgs)
			}
			if tc.childPush {
				if len(p.queries) != 1 {
					t.Fatalf("子Push Query=%d", len(p.queries))
				}
				column := "amount"
				if p.failPush {
					column = ""
				}
				t12BackgroundQuery(t, p.queries[0], t12ChildPush, t12BackgroundArgs(float64(amount), float64(id)), column, amount)
			} else if len(p.queries) != 0 {
				t.Fatal("Rollback後の子Push")
			}
			returned, err := os.ReadFile(filepath.Join(dir, "child-returned"))
			if err != nil || string(returned) != strconv.Itoa(id) {
				t.Fatalf("子の正常応答を親が確認できず: %q %v", returned, err)
			}
			if tc.parentPush {
				parentEvents += strconv.Itoa(tc.input) + ","
			}
			marks, err := os.ReadFile(filepath.Join(dir, "parent-events"))
			if err != nil || string(marks) != parentEvents {
				t.Fatalf("親自身のPush=%q、期待%q err=%v", marks, parentEvents, err)
			}
			got := decodeTestJSONObject(t, res.Body.Bytes())
			if tc.mode == "rollback" {
				if res.Code != 500 || got["success"] != false {
					t.Fatalf("親例外の応答=%d %s", res.Code, res.Body.Bytes())
				}
			} else {
				want := map[string]any{"success": tc.mode != "business-failure", "status": float64(200), "result": float64(tc.input)}
				if res.Code != 200 || !reflect.DeepEqual(got, want) {
					t.Fatalf("起点応答=%d %s、期待%v", res.Code, res.Body.Bytes(), want)
				}
			}
			rows, err := observer.QueryContext(ctx, "SELECT id,amount FROM notices ORDER BY id")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var gotRows [][2]int
			for rows.Next() {
				var row [2]int
				if err := rows.Scan(&row[0], &row[1]); err != nil {
					t.Fatal(err)
				}
				gotRows = append(gotRows, row)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotRows, committed) || db.Stats().InUse != 0 {
				t.Fatalf("確定行=%v、期待%v 使用中=%d", gotRows, committed, db.Stats().InUse)
			}
			t.Logf("順序=%v 親Push累計=%s HTTP=%d 確定行=%v", p.events, marks, res.Code, gotRows)
		})
	}
}

func TestT12ScheduledSQL(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	p := t12BackgroundPool(t, filepath.Join(dir, "job.db"))
	writeTestFile(t, filepath.Join(dir, "api.json"), `{"daily":{"type":"schedule","script":"job.js","trigger":{"type":"cron","value":"0 0 1 1 *"},"runtime":{"capabilities":["sql"],"sqlFiles":["./allowed.sql"],"timeout":5}}}`)
	// 同文の有効なファイルを二つ用意し、許可リストだけを相違点にする。
	for _, file := range []string{"allowed.sql", "excluded.sql"} {
		writeTestFile(t, filepath.Join(dir, file), `SELECT CAST(/*item*/0 AS INT) AS item WHERE /*job*/'x'='daily' AND /*trigger*/'x'='cron'`)
	}
	writeTestFile(t, filepath.Join(dir, "job.js"), `
if (typeof nyanRunSQL !== "function" || typeof nyanTx !== "undefined" || typeof nyanCallMe !== "undefined") throw new Error("制限付きruntimeの契約");
const p = nyanAllParams;
const rows = nyanRunSQL(p.file,{item:p.item,job:p.nyan_job_name,trigger:p.nyan_schedule_trigger_type});
if (!Array.isArray(rows) || rows.length !== 1 || !Number.isInteger(rows[0].item)) throw new Error("返却行とJS型");
({item:rows[0].item,kind:typeof rows[0].item});`)
	cfg := loadTestAPIConfig(t, filepath.Join(dir, "api.json"))
	job, ok := cfg.Snapshot.Schedules["daily"]
	if !ok {
		t.Fatal("ジョブ設定なし")
	}
	for _, tc := range []struct {
		name, file string
		item       int
	}{
		{"S01", "allowed.sql", 37}, {"S02", "excluded.sql", 52}, {"S03", "allowed.sql", 83},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.events, p.queries, p.execCalls = nil, nil, 0
			body, err := runScheduleScriptWithSnapshot(cfg.Snapshot, job, map[string]any{"nyan_job_name": job.name, "nyan_schedule_trigger_type": job.trigger.Type, "item": tc.item, "file": "./" + tc.file})
			if tc.name == "S02" {
				if len(p.events) != 0 || len(p.queries) != 0 {
					t.Fatalf("許可外SQLがドライバに到達: %v", p.events)
				}
				if err == nil || !strings.HasPrefix(err.Error(), "script execution error: SQL file is not allowed for this runtime at ") || body != "" {
					t.Fatalf("許可リストの拒否理由: %v 本文=%q", err, body)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(p.events, []string{"begin", "query", "commit-start", "commit-ok"}) || len(p.queries) != 1 {
					t.Fatalf("ジョブのTx・SQL順序=%v", p.events)
				}
				t12BackgroundQuery(t, p.queries[0], t12ScheduledSelect, t12BackgroundArgs(int64(tc.item), "daily", "cron"), "item", tc.item)
				if !reflect.DeepEqual(decodeTestJSONObject(t, []byte(body)), map[string]any{"item": float64(tc.item), "kind": "number"}) {
					t.Fatalf("ジョブ結果=%s", body)
				}
			}
			if p.execCalls != 0 || db.Stats().InUse != 0 {
				t.Fatalf("Exec=%d 接続使用中=%d", p.execCalls, db.Stats().InUse)
			}
			t.Logf("順序=%v 結果=%q エラー=%v", p.events, body, err)
		})
	}
}

// T12-D。公開応答と別に、製品プールを通ったQuery・Txの順序と要求終了時の返却を照合する。
func t12RouteCalls(t *testing.T, p *t12BackgroundProbe, queries int, events ...string) {
	t.Helper()
	if len(p.queries) != queries || p.execCalls != 0 || !reflect.DeepEqual(p.events, events) || db.Stats().InUse != 0 {
		t.Fatalf("ドライバ到達: Query=%d Exec=%d 順序=%v 使用中=%d、期待Query=%d 順序=%v", len(p.queries), p.execCalls, p.events, db.Stats().InUse, queries, events)
	}
}

func TestT12OAuthSQL(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "oauth.db")
	fixture, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fixture.Exec("CREATE TABLE policy(slot INT PRIMARY KEY,tool TEXT,member INT); INSERT INTO policy VALUES (11,'tool',31),(12,'tool',0),(13,'tool',43),(14,'tool',47)")
	closeErr := fixture.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("合成判定行の準備: %v %v", err, closeErr)
	}
	p := t12BackgroundPool(t, path)
	writeTestFile(t, filepath.Join(dir, "api.json"), `{
"auth_meta":{"type":"api"},"resource_meta":{"type":"api"},
"authorize":{"script":"unused.js"},"token":{"script":"unused.js"},"register":{"script":"unused.js"},
"verify":{"script":"verify.js","scopes":["read"],"runtime":{"capabilities":["sql"],"sqlFiles":["policy.sql"]}},
"tool":{"script":"tool.js","scopes":["read"]},
"mcp":{"type":"mcp","transport":"streamable_http","tools":["tool"],"allowedOrigins":["https://service.example"],
"redirectURIAllowedPrefixes":["https://service.example/"],"oauthRuntime":{"timeout":5},
"oauth":{"authorizationServerMetadata":"auth_meta","protectedResourceMetadata":"resource_meta","authorize":"authorize","token":"token","register":"register","verifyAccess":"verify"}}}`)
	writeTestFile(t, filepath.Join(dir, "unused.js"), `throw new Error("対象外のフック");`)
	for _, file := range []string{"policy.sql", "excluded.sql"} {
		writeTestFile(t, filepath.Join(dir, file), "SELECT member FROM policy WHERE slot=/*slot*/0 AND tool=/*tool*/'x'")
	}
	writeTestFile(t, filepath.Join(dir, "business.sql"), "SELECT CAST(/*member*/0 AS INT)*100+CAST(/*units*/0 AS INT) AS total")
	writeTestFile(t, filepath.Join(dir, "verify.js"), `
if(typeof nyanRunSQL!=="function" || typeof nyanCallMe!=="undefined") throw new Error("制限付き実行環境");
const keys=["alpha","beta","gamma","delta"].map(k=>"Bearer t12-synthetic-"+k);
const slot=11+keys.indexOf(nyanAllParams.authorization);
let rows;
try {
    rows=nyanRunSQL(slot===13 ? "./excluded.sql" : "./policy.sql",{slot,tool:nyanAllParams.tool});
} catch (cause) {
    // 制限付きconsoleは引数の個数だけを記録する。固定理由を識別した印を残して同じ例外を返す。
    if(cause==="SQL file is not allowed for this runtime") console.log(0,0,0);
    throw cause;
}
if (!Array.isArray(rows) || rows.length!==1 || !Number.isInteger(rows[0].member)) throw new Error("判定行");
rows[0].member===0 ? {authenticated:false} : {authenticated:true,principal:{member:String(rows[0].member)}};`)
	writeTestFile(t, filepath.Join(dir, "tool.js"), `
const nyanAcceptedParams={"units":1};
if(typeof nyanAllParams.mcp_principal.member!=="string" || !Number.isInteger(nyanAllParams.units)) throw new Error("principalまたは入力の型");
const rows=nyanRunSQL("./business.sql",{member:nyanAllParams.mcp_principal.member,units:nyanAllParams.units});
if(!Array.isArray(rows) || rows.length!==1 || !Number.isInteger(rows[0].total)) throw new Error("業務結果");
({total:rows[0].total});`)
	s := loadTestAPIConfig(t, filepath.Join(dir, "api.json")).Snapshot
	server := s.Definitions["mcp"]
	logs := captureServiceLogs(t, slog.LevelDebug)
	const authSQL = "SELECT member FROM policy WHERE slot=@p1 AND tool=@p2"
	const businessSQL = "SELECT CAST(@p1 AS INT)*100+CAST(@p2 AS INT) AS total"
	const challenge = `Bearer resource_metadata="https://service.example/resource_meta", scope="read", error="invalid_token", error_description="Authentication or authorization is required"`
	for _, tc := range []struct {
		name, key                  string
		slot, member, units, total int
	}{
		{"O01", "alpha", 11, 31, 7, 3107}, {"O02", "beta", 12, 0, 9, 0},
		{"O03", "gamma", 13, 43, 13, 0}, {"O04", "delta", 14, 47, 19, 4719},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.events, p.queries = nil, nil
			logs.Reset()
			input := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"tool","arguments":{"units":%d}}}`, tc.slot, tc.units)
			req := httptest.NewRequest(http.MethodPost, "https://service.example/mcp", strings.NewReader(input))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion20251125)
			key := "t12-synthetic-" + tc.key
			req.Header.Set("Authorization", "Bearer "+key)
			res := httptest.NewRecorder()
			handleMCPRequestWithSnapshot(s, res, req, "mcp", server)
			rejections := 0
			for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
				var event struct {
					Message string `json:"msg"`
					Count   int    `json:"argument_count"`
				}
				if json.Unmarshal(line, &event) == nil && event.Message == "script_console_suppressed" && event.Count == 3 {
					rejections++
				}
			}
			switch tc.name {
			case "O03":
				t12RouteCalls(t, p, 0)
			case "O02":
				t12RouteCalls(t, p, 1, "begin", "query", "commit-start", "commit-ok")
			default:
				t12RouteCalls(t, p, 2, "begin", "query", "commit-start", "commit-ok", "begin", "query", "commit-start", "commit-ok")
			}
			if (tc.name == "O03" && rejections != 1) || (tc.name != "O03" && rejections != 0) {
				t.Fatal("実要求内の許可リスト拒否の識別")
			}
			if tc.name != "O03" {
				t12BackgroundQuery(t, p.queries[0], authSQL, t12BackgroundArgs(int64(tc.slot), "tool"), "member", tc.member)
			}
			envelope := decodeTestJSONObject(t, res.Body.Bytes())
			result, ok := envelope["result"].(map[string]any)
			if len(envelope) != 3 || envelope["jsonrpc"] != "2.0" || envelope["id"] != float64(tc.slot) || !ok {
				t.Fatal("JSON-RPC応答の対応")
			}
			if tc.total != 0 {
				t12BackgroundQuery(t, p.queries[1], businessSQL, t12BackgroundArgs(strconv.Itoa(tc.member), int64(tc.units)), "total", tc.total)
				want := map[string]any{"total": float64(tc.total)}
				blocks, _ := result["content"].([]any)
				if res.Code != 200 || len(result) != 2 || len(blocks) != 1 || !reflect.DeepEqual(result["structuredContent"], want) || res.Header().Get("WWW-Authenticate") != "" {
					t.Fatal("成功時のHTTP・MCP結果")
				}
				block, _ := blocks[0].(map[string]any)
				raw, _ := block["text"].(string)
				if len(block) != 2 || block["type"] != "text" || !reflect.DeepEqual(decodeTestJSONObject(t, []byte(raw)), want) {
					t.Fatal("MCP textの業務値")
				}
			} else {
				want := map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "Authentication or authorization is required"}}, "_meta": map[string]any{"mcp/www_authenticate": []any{challenge}}}
				if res.Code != 401 || res.Header().Get("WWW-Authenticate") != challenge || !reflect.DeepEqual(result, want) {
					t.Fatal("拒否時のHTTP・チャレンジ・MCP結果")
				}
				// 公開401は原因を伏せる。同じ設定と入力で検証フックの内部判定も独立に照合する。
				p.queries, p.events = nil, nil
				urls, err := deriveMCPRuntimeURLs(req, "mcp", server)
				if err != nil {
					t.Fatal(err)
				}
				principal, allowed, forbidden, cause := validateMCPAccessToken(s, "mcp", server, urls, req, "tool", []string{"read"})
				if principal != nil || allowed || forbidden {
					t.Fatal("認証拒否の判定")
				}
				if tc.name == "O02" {
					if cause != nil {
						t.Fatal("認証判定行による拒否を確認できない")
					}
					t12RouteCalls(t, p, 1, "begin", "query", "commit-start", "commit-ok")
					t12BackgroundQuery(t, p.queries[0], authSQL, t12BackgroundArgs(int64(tc.slot), "tool"), "member", 0)
				} else {
					if cause == nil || !strings.HasPrefix(cause.Error(), "script execution error: SQL file is not allowed for this runtime at ") {
						t.Fatal("許可リストの拒否理由が一致しない")
					}
					t12RouteCalls(t, p, 0)
				}
			}
			if strings.Contains(logs.String(), "t12-synthetic-") || strings.Contains(res.Body.String(), "t12-synthetic-") || strings.Contains(fmt.Sprint(res.Header()), "t12-synthetic-") {
				t.Fatal("合成認証値の露出")
			}
		})
	}
}

func TestT12WebSocketAPISQL(t *testing.T) {
	dir := t.TempDir()
	p := t12BackgroundPool(t, filepath.Join(dir, "socket.db"))
	writeTestFile(t, filepath.Join(dir, "api.json"), `{"lookup":{"sql":["lookup.sql"]}}`)
	writeTestFile(t, filepath.Join(dir, "lookup.sql"), "SELECT CAST(/*item*/0 AS INT)+CASE /*label*/'x' WHEN 'north' THEN 5 WHEN 'west' THEN 4 ELSE 0 END AS total")
	setTestAPISnapshot(t, loadTestAPIConfig(t, filepath.Join(dir, "api.json")).Snapshot)
	old := config.BasicAuth
	config.BasicAuth = BasicAuthConfig{Username: "unit-user", Password: "unit-fixture"}
	t.Cleanup(func() { config.BasicAuth = old })
	req := httptest.NewRequest(http.MethodGet, "/channel", nil)
	req.SetBasicAuth("unit-user", "unit-fixture")
	for _, tc := range []struct {
		name, label string
		item, total int
	}{{"W01", "north", 17, 22}, {"W02", "west", 86, 90}} {
		t.Run(tc.name, func(t *testing.T) {
			p.events, p.queries = nil, nil
			msg := fmt.Sprintf(`{"api":"lookup","item":%d,"label":%q}`, tc.item, tc.label)
			raw := executeWebSocketAPIMessage(req, []byte(msg))
			t12RouteCalls(t, p, 1, "query")
			t12BackgroundQuery(t, p.queries[0], "SELECT CAST(@p1 AS INT)+CASE @p2 WHEN 'north' THEN 5 WHEN 'west' THEN 4 ELSE 0 END AS total", t12BackgroundArgs(float64(tc.item), tc.label), "total", tc.total)
			want := map[string]any{"success": true, "status": float64(200), "result": []any{map[string]any{"total": float64(tc.total)}}}
			if !reflect.DeepEqual(decodeTestJSONObject(t, raw), want) {
				t.Fatal("受信メッセージと公開行の対応")
			}
		})
	}
}

func TestT12OutboundWSClientSQL(t *testing.T) {
	resetJavascriptInclude(t)
	dir := t.TempDir()
	p := t12BackgroundPool(t, filepath.Join(dir, "outbound.db"))
	const timeout = 4 * time.Second
	var attempts atomic.Int32
	type upgradeResult struct {
		conn *websocket.Conn
		err  error
	}
	accepted := make(chan upgradeResult)
	closing := make(chan struct{})
	handlerDone := make(chan struct{})
	// 最初の接続を試験側に引き渡す。以降の接続は数えて拒否し、停止時に照合する。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) != 1 {
			http.Error(w, "unexpected connection", http.StatusConflict)
			return
		}
		defer close(handlerDone)
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		select {
		case accepted <- upgradeResult{conn, err}:
		case <-closing:
			if conn != nil {
				conn.Close()
			}
		}
	}))
	defer server.Close()
	defer close(closing)
	if !server.Listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		t.Fatal("模擬対向のアドレス")
	}
	writeTestFile(t, filepath.Join(dir, "api.json"), fmt.Sprintf(`{"inbox":{"type":"ws_client","script":"inbox.js","connectURL":%q}}`, "ws"+strings.TrimPrefix(server.URL, "http")))
	writeTestFile(t, filepath.Join(dir, "inbox.sql"), "SELECT CAST(/*item*/0 AS INT)*2+CASE /*tag*/'x' WHEN 'red' THEN 5 WHEN 'blue' THEN 7 ELSE 0 END AS reply")
	writeTestFile(t, filepath.Join(dir, "inbox.js"), `
const p=nyanAllParams;
if(p.ws_client!=="inbox" || p.ws_message_type!=="text") throw new Error("受信経路");
const msg=p.ws_message_json;
const rows=nyanRunSQL("./inbox.sql",{item:msg.item,tag:msg.tag});
if(!Array.isArray(rows) || rows.length!==1 || !Number.isInteger(rows[0].reply)) throw new Error("返信行の型");
({tag:msg.tag,reply:rows[0].reply});`)
	s := loadTestAPIConfig(t, filepath.Join(dir, "api.json")).Snapshot
	setTestAPISnapshot(t, s)
	cfg, ok := s.WSClients["inbox"]
	if !ok {
		t.Fatal("ws_clientのロード")
	}
	client := newWSClientRuntime(cfg)
	go client.run()
	stop := func() {
		client.update(nil)
		waitForSignal(t, client.done, "ws_client終了")
	}
	defer stop()
	var peer *websocket.Conn
	select {
	case result := <-accepted:
		if result.err != nil {
			t.Fatal(result.err)
		}
		peer = result.conn
	case <-time.After(timeout):
		t.Fatal("ws_client接続期限")
	}
	defer peer.Close()
	cases := []struct {
		tag         string
		item, reply int
	}{{"red", 23, 51}, {"blue", 41, 89}}
	for i, tc := range cases {
		if err := peer.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
			t.Fatal(err)
		}
		if err := peer.WriteJSON(map[string]any{"item": tc.item, "tag": tc.tag}); err != nil {
			t.Fatal(err)
		}
		if err := peer.SetReadDeadline(time.Now().Add(timeout)); err != nil {
			t.Fatal(err)
		}
		kind, raw, err := peer.ReadMessage()
		if err != nil {
			t.Fatalf("返信受信: %v", err)
		}
		want := map[string]any{"tag": tc.tag, "reply": float64(tc.reply)}
		if kind != websocket.TextMessage || !reflect.DeepEqual(decodeTestJSONObject(t, raw), want) {
			t.Fatalf("受信メッセージと返信の対応: 期待%v 実測%s", want, raw)
		}
		// 返信ごとにプール返却を確認。単一接続を借りて通算回数を読み、次の入力を送る前に返す。
		if db.Stats().InUse != 0 {
			t.Fatal("返信時に接続未返却")
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		conn, err := db.Conn(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		count := len(p.queries)
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		if count != i+1 {
			t.Fatalf("返信時Query累計=%d、期待%d", count, i+1)
		}
	}
	stop()
	waitForSignal(t, handlerDone, "模擬対向のハンドラ終了")
	// doneを待ってから計測値を読み、バックグラウンドJSと試験側の競合を防ぐ。
	t12RouteCalls(t, p, 2, "begin", "query", "commit-start", "commit-ok", "begin", "query", "commit-start", "commit-ok")
	for i, tc := range cases {
		t12BackgroundQuery(t, p.queries[i], "SELECT CAST(@p1 AS INT)*2+CASE @p2 WHEN 'red' THEN 5 WHEN 'blue' THEN 7 ELSE 0 END AS reply", t12BackgroundArgs(int64(tc.item), tc.tag), "reply", tc.reply)
	}
	if attempts.Load() != 1 || !client.stopped || client.conn != nil || client.desired != nil || client.dialCancel != nil {
		t.Fatal("ws_clientの終了・接続回収")
	}
	if err := peer.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatal(err)
	}
	_, _, err := peer.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseAbnormalClosure, websocket.CloseNormalClosure, websocket.CloseGoingAway) && !errors.Is(err, io.EOF) {
		t.Fatalf("模擬対向が接続終了を確認できない: %v", err)
	}
}
