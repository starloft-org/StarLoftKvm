package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/protocol"
)

func TestValidatePullImageParams(t *testing.T) {
	valid := PullImageParams{File: "ubuntu-24.04.qcow2", URL: "https://img.example.com/images/ubuntu-24.04.qcow2", Sha256: strings.Repeat("a", 64), SizeBytes: 10}
	if err := validatePullImageParams(&valid); err != nil {
		t.Fatalf("valid params rejected: %v", err)
	}
	cases := []PullImageParams{
		{File: "../ubuntu.qcow2", URL: valid.URL, Sha256: valid.Sha256, SizeBytes: 1},
		{File: "ubuntu.qcow2", URL: "ftp://img.example.com/a.qcow2", Sha256: valid.Sha256, SizeBytes: 1},
		{File: "ubuntu.qcow2", URL: valid.URL, Sha256: "xyz", SizeBytes: 1},
		{File: "ubuntu.qcow2", URL: valid.URL, Sha256: valid.Sha256, SizeBytes: 0},
		{File: "ubuntu.img", URL: valid.URL, Sha256: valid.Sha256, SizeBytes: 1},
	}
	for i := range cases {
		if err := validatePullImageParams(&cases[i]); err == nil {
			t.Errorf("case %d accepted, want error", i)
		}
	}
}

func newImageTestRunner(t *testing.T) (*Runner, string) {
	t.Helper()
	dir := t.TempDir()
	return &Runner{cfg: config.Config{ImageDir: dir}, logger: log.New(io.Discard, "", 0)}, dir
}

func TestDownloadImageVerifiesDigestAndSize(t *testing.T) {
	body := []byte("fake qcow2 content for downloader test")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	}))
	defer ts.Close()
	runner, dir := newImageTestRunner(t)

	params := PullImageParams{File: "test.qcow2", URL: ts.URL + "/test.qcow2", Sha256: sha, SizeBytes: int64(len(body))}
	tmpName, written, err := runner.downloadImage(context.Background(), params)
	if err != nil {
		t.Fatalf("downloadImage: %v", err)
	}
	if written != int64(len(body)) {
		t.Fatalf("written = %d, want %d", written, len(body))
	}
	got, err := os.ReadFile(tmpName)
	if err != nil || string(got) != string(body) {
		t.Fatalf("downloaded content mismatch: err=%v", err)
	}
	_ = os.Remove(tmpName)

	bad := params
	bad.Sha256 = strings.Repeat("0", 64)
	if _, _, err := runner.downloadImage(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("wrong digest error = %v, want SHA256 error", err)
	}
	badSize := params
	badSize.SizeBytes = params.SizeBytes + 1
	if _, _, err := runner.downloadImage(context.Background(), badSize); err == nil {
		t.Fatal("wrong size unexpectedly succeeded")
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		t.Errorf("leftover temp file after failed download: %s", entry.Name())
	}
}

func TestPullImageExistingFile(t *testing.T) {
	runner, dir := newImageTestRunner(t)
	content := []byte("existing qcow2 placeholder")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	file := "ubuntu-24.04.qcow2"
	if err := os.WriteFile(filepath.Join(dir, file), content, 0600); err != nil {
		t.Fatal(err)
	}
	params := PullImageParams{File: file, URL: "http://192.0.2.1/" + file, Sha256: sha, SizeBytes: int64(len(content))}
	raw, _ := json.Marshal(params)
	cmd := protocol.Command{CmdID: "cmd-test-1", Action: "pull-image", Params: raw}
	data, msg := runner.pullImage(context.Background(), cmd)
	if msg != "" {
		t.Fatalf("pullImage: %s", msg)
	}
	result, ok := data.(map[string]interface{})
	if !ok || result["already_present"] != true {
		t.Fatalf("unexpected result: %#v", data)
	}

	params.Sha256 = strings.Repeat("0", 64)
	raw, _ = json.Marshal(params)
	data, msg = runner.pullImage(context.Background(), protocol.Command{CmdID: "cmd-test-2", Action: "pull-image", Params: raw})
	if msg == "" || !strings.Contains(msg, "拒绝覆盖") {
		t.Fatalf("mismatched existing file should be rejected, got data=%v msg=%q", data, msg)
	}
}
