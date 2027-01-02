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
	valid := PullImageParams{File: "ubuntu-24.04.qcow2", URL: "https://img.example.com/images/ubuntu-24.04.qcow2", Sha256: strings.Repeat("a", 64), SizeBytes: 10, Token: "pull-token"}
	if err := validatePullImageParams(&valid); err != nil {
		t.Fatalf("valid params rejected: %v", err)
	}
	cases := []PullImageParams{
		{File: "../ubuntu.qcow2", URL: valid.URL, Sha256: valid.Sha256, SizeBytes: 1, Token: valid.Token},
		{File: "ubuntu.qcow2", URL: "ftp://img.example.com/a.qcow2", Sha256: valid.Sha256, SizeBytes: 1, Token: valid.Token},
		{File: "ubuntu.qcow2", URL: valid.URL, Sha256: "xyz", SizeBytes: 1, Token: valid.Token},
		{File: "ubuntu.qcow2", URL: valid.URL, Sha256: valid.Sha256, SizeBytes: 0, Token: valid.Token},
		{File: "ubuntu.img", URL: valid.URL, Sha256: valid.Sha256, SizeBytes: 1, Token: valid.Token},
		{File: "ubuntu.qcow2", URL: valid.URL, Sha256: valid.Sha256, SizeBytes: 1},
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
	f := newFakeHost()
	runner := &Runner{cfg: config.Config{ImageDir: dir}, logger: log.New(io.Discard, "", 0)}
	runner.exec = f.exec
	return runner, dir
}

// fakeQcow2 生成带 qcow2 魔数的镜像内容，用于模拟真实 qcow2 文件头。
func fakeQcow2(payload string) []byte {
	return append(append([]byte{}, qcow2Magic...), []byte(payload)...)
}

func TestDownloadImageVerifiesDigestAndSize(t *testing.T) {
	body := fakeQcow2("content for downloader test")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	}))
	defer ts.Close()
	runner, dir := newImageTestRunner(t)

	params := PullImageParams{File: "test.qcow2", URL: ts.URL + "/test.qcow2", Sha256: sha, SizeBytes: int64(len(body)), Token: "pull-token"}
	tmpName, written, err := runner.downloadImage(context.Background(), params)
	if err != nil {
		t.Fatalf("downloadImage: %v", err)
	}
	if written != int64(len(body)) {
		t.Fatalf("written = %d, want %d", written, len(body))
	}
	if gotAuth != "Bearer pull-token" {
		t.Fatalf("Authorization = %q, want Bearer pull-token", gotAuth)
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

// 20：已有镜像同样要做大小与 qcow2 格式校验。
func TestPullImageExistingFile(t *testing.T) {
	runner, dir := newImageTestRunner(t)
	content := fakeQcow2("existing qcow2 placeholder")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	file := "ubuntu-24.04.qcow2"
	if err := os.WriteFile(filepath.Join(dir, file), content, 0600); err != nil {
		t.Fatal(err)
	}
	params := PullImageParams{File: file, URL: "http://192.0.2.1/" + file, Sha256: sha, SizeBytes: int64(len(content)), Token: "pull-token"}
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

// 20：已有镜像摘要一致但格式错误必须拒绝，不能跳过 qcow2 校验。
func TestPullImageExistingFileRejectsBadFormat(t *testing.T) {
	runner, dir := newImageTestRunner(t)
	content := []byte("plain text placeholder, not a qcow2 image")
	sum := sha256.Sum256(content)
	file := "bad-format.qcow2"
	if err := os.WriteFile(filepath.Join(dir, file), content, 0600); err != nil {
		t.Fatal(err)
	}
	params := PullImageParams{File: file, URL: "http://192.0.2.1/" + file, Sha256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(content)), Token: "pull-token"}

	_, msg := runner.pullImage(context.Background(), protocol.Command{CmdID: "cmd-test-3", Action: "pull-image", Params: mustJSONBytes(params)})
	if msg == "" || !strings.Contains(msg, "qcow2") {
		t.Fatalf("已有镜像格式错误应被拒绝: %q", msg)
	}
}

// 20：已有镜像与清单申报大小不一致必须拒绝。
func TestPullImageExistingFileRejectsSizeMismatch(t *testing.T) {
	runner, dir := newImageTestRunner(t)
	content := fakeQcow2("size mismatch case")
	sum := sha256.Sum256(content)
	file := "size-mismatch.qcow2"
	if err := os.WriteFile(filepath.Join(dir, file), content, 0600); err != nil {
		t.Fatal(err)
	}
	params := PullImageParams{File: file, URL: "http://192.0.2.1/" + file, Sha256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(content)) + 8, Token: "pull-token"}

	_, msg := runner.pullImage(context.Background(), protocol.Command{CmdID: "cmd-test-4", Action: "pull-image", Params: mustJSONBytes(params)})
	if msg == "" || !strings.Contains(msg, "大小") {
		t.Fatalf("已有镜像大小不符应被拒绝: %q", msg)
	}
}

// 20：新下载的镜像同样走 qcow2 校验，格式错误不落盘。
func TestPullImageDownloadedFileValidatesQcow2(t *testing.T) {
	badBody := []byte("downloaded but not qcow2")
	badSum := sha256.Sum256(badBody)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(badBody)
	}))
	defer ts.Close()
	runner, dir := newImageTestRunner(t)
	params := PullImageParams{File: "bad-download.qcow2", URL: ts.URL + "/bad-download.qcow2", Sha256: hex.EncodeToString(badSum[:]), SizeBytes: int64(len(badBody)), Token: "pull-token"}

	_, msg := runner.pullImage(context.Background(), protocol.Command{CmdID: "cmd-test-5", Action: "pull-image", Params: mustJSONBytes(params)})
	if msg == "" || !strings.Contains(msg, "qcow2") {
		t.Fatalf("格式错误的新下载镜像应被拒绝: %q", msg)
	}
	if _, err := os.Stat(filepath.Join(dir, params.File)); !os.IsNotExist(err) {
		t.Fatal("校验失败的镜像不应落盘")
	}
}

// mustJSONBytes 序列化参数，供 pull-image 指令使用。
func mustJSONBytes(v interface{}) json.RawMessage {
	body, _ := json.Marshal(v)
	return body
}
