package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

var (
	pullImageFilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,240}(?i:\.qcow2)$`)
	sha256Pattern        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// qcow2Magic 是 qcow2 文件头前 4 字节（"QFI\xfb"），与 qemu-img 的格式判定一致。
	qcow2Magic = []byte{0x51, 0x46, 0x49, 0xfb}
)

// PullImageParams 是主控下发的 pull-image 参数。URL 指向镜像服务器，宿主机下载后必须校验
// SHA256 和大小，再经 qemu-img 确认为 qcow2 才原子落到 image_dir。
type PullImageParams struct {
	File      string `json:"file"`
	URL       string `json:"url"`
	Sha256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Token     string `json:"token"`
}

func validatePullImageParams(p *PullImageParams) error {
	if p.File == "" || filepath.Base(p.File) != p.File || strings.HasPrefix(p.File, ".") ||
		strings.ContainsAny(p.File, "\x00\r\n") || strings.Contains(p.File, "..") || !pullImageFilePattern.MatchString(p.File) {
		return errors.New("file 必须是 image_dir 内的单层 .qcow2 文件名")
	}
	if !sha256Pattern.MatchString(p.Sha256) {
		return errors.New("sha256 必须是 64 位小写十六进制")
	}
	parsed, err := url.Parse(p.URL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.User != nil {
		return errors.New("url 必须是有效的 http(s) 地址且不能包含用户信息")
	}
	if p.SizeBytes <= 0 {
		return errors.New("size_bytes 必须大于 0")
	}
	if strings.TrimSpace(p.Token) == "" {
		return errors.New("token 不能为空")
	}
	return nil
}

// pullImage 执行主控下发的 pull-image。该指令不针对实例，幂等：文件已存在且内容匹配时直接成功；
// 已存在但内容不符时拒绝覆盖，避免破坏引用该母镜像的已有实例差分盘。
func (r *Runner) pullImage(ctx context.Context, cmd protocol.Command) (interface{}, string) {
	var p PullImageParams
	if err := json.Unmarshal(cmd.Params, &p); err != nil {
		return nil, "pull-image 参数不是有效 JSON"
	}
	p.File = strings.TrimSpace(p.File)
	p.URL = strings.TrimSpace(p.URL)
	p.Sha256 = strings.ToLower(strings.TrimSpace(p.Sha256))
	p.Token = strings.TrimSpace(p.Token)
	if err := validatePullImageParams(&p); err != nil {
		return nil, err.Error()
	}

	lockValue, _ := r.imageLocks.LoadOrStore(p.File, &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()

	dest := filepath.Join(r.cfg.ImageDir, p.File)
	if info, err := os.Lstat(dest); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, "镜像目标已存在但不是普通文件: " + p.File
		}
		existingSHA, hashErr := fileSHA256(dest)
		if hashErr != nil {
			return nil, "读取已有镜像失败: " + hashErr.Error()
		}
		if existingSHA != p.Sha256 {
			return nil, "镜像已存在且 SHA256 不一致，拒绝覆盖: " + p.File
		}
		// 已有文件与新下载文件共用同一套大小 / qcow2 校验：摘要一致但格式错误或大小不符同样拒绝。
		if _, err := r.verifyQcow2(ctx, dest, p.SizeBytes); err != nil {
			return nil, "已有镜像校验失败: " + err.Error()
		}
		return pullImageResult(p, info.Size(), true), ""
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "检查镜像目标失败: " + err.Error()
	}

	tmpName, written, err := r.downloadImage(ctx, p)
	if err != nil {
		return nil, err.Error()
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := r.verifyQcow2(ctx, tmpName, p.SizeBytes); err != nil {
		return nil, err.Error()
	}
	if err := os.Chmod(tmpName, 0600); err != nil {
		return nil, "设置镜像权限失败: " + err.Error()
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return nil, "保存镜像失败: " + err.Error()
	}
	committed = true
	r.logger.Printf("镜像拉取成功 file=%s size=%d", p.File, written)
	return pullImageResult(p, written, false), ""
}

func pullImageResult(p PullImageParams, size int64, alreadyPresent bool) map[string]interface{} {
	return map[string]interface{}{
		"file":            p.File,
		"sha256":          p.Sha256,
		"size_bytes":      size,
		"already_present": alreadyPresent,
		"status":          "ready",
	}
}

// downloadImage 下载到 image_dir 下的隐藏临时文件，同时计算 SHA256 并校验大小。
// 成功时返回已关闭的临时文件路径，调用方负责校验 qcow2 后原子重命名。
func (r *Runner) downloadImage(ctx context.Context, p PullImageParams) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return "", 0, fmt.Errorf("创建下载请求失败: %w", err)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "starloft-server-agent")
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("下载镜像失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", 0, fmt.Errorf("下载镜像失败: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != p.SizeBytes {
		return "", 0, fmt.Errorf("镜像大小与清单不一致: Content-Length=%d，期望 %d", resp.ContentLength, p.SizeBytes)
	}

	tmp, err := os.CreateTemp(r.cfg.ImageDir, ".pull-image-*")
	if err != nil {
		return "", 0, fmt.Errorf("创建镜像临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	closed := false
	success := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !success {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return "", 0, fmt.Errorf("设置临时文件权限失败: %w", err)
	}
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, p.SizeBytes+1))
	if err != nil {
		return "", 0, fmt.Errorf("下载镜像中断: %w", err)
	}
	if written != p.SizeBytes {
		return "", 0, fmt.Errorf("镜像大小与清单不一致: 收到 %d 字节，期望 %d 字节", written, p.SizeBytes)
	}
	if digest := hex.EncodeToString(hasher.Sum(nil)); digest != p.Sha256 {
		return "", 0, errors.New("镜像 SHA256 校验失败")
	}
	if err := tmp.Sync(); err != nil {
		return "", 0, fmt.Errorf("同步临时镜像失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return "", 0, fmt.Errorf("关闭临时镜像失败: %w", err)
	}
	closed = true
	success = true
	return tmpName, written, nil
}

// imageSpec 是 qemu-img info 中建机需要的字段。
type imageSpec struct {
	Format       string `json:"format"`
	VirtualBytes int64  `json:"virtual-size"`
}

// imageSpecOf 读取 qemu-img info 的格式与虚拟容量。
func (r *Runner) imageSpecOf(ctx context.Context, path string) (imageSpec, error) {
	out, err := r.runHost(ctx, "qemu-img", "info", "--output=json", path)
	if err != nil {
		return imageSpec{}, err
	}
	var spec imageSpec
	if err := json.Unmarshal([]byte(out), &spec); err != nil {
		return imageSpec{}, errors.New("qemu-img info 输出不是有效 JSON")
	}
	return spec, nil
}

// verifyQcow2 是母镜像与已下载镜像的统一校验入口：普通文件、大小与清单一致、
// 文件头为 qcow2 魔数、qemu-img 确认为 qcow2 且虚拟容量有效。expectedSize<=0 表示不校验大小。
func (r *Runner) verifyQcow2(ctx context.Context, path string, expectedSize int64) (imageSpec, error) {
	info, err := os.Stat(path)
	if err != nil {
		return imageSpec{}, fmt.Errorf("读取镜像文件: %w", err)
	}
	if !info.Mode().IsRegular() {
		return imageSpec{}, errors.New("镜像不是普通文件")
	}
	if info.Size() <= 0 {
		return imageSpec{}, errors.New("镜像文件为空")
	}
	if expectedSize > 0 && info.Size() != expectedSize {
		return imageSpec{}, fmt.Errorf("镜像大小与清单不一致: 实际 %d 字节，期望 %d 字节", info.Size(), expectedSize)
	}
	head := make([]byte, len(qcow2Magic))
	file, err := os.Open(path)
	if err != nil {
		return imageSpec{}, fmt.Errorf("读取镜像头失败: %w", err)
	}
	_, readErr := io.ReadFull(file, head)
	closeErr := file.Close()
	if readErr != nil {
		return imageSpec{}, fmt.Errorf("读取镜像头失败: %w", readErr)
	}
	if closeErr != nil {
		return imageSpec{}, fmt.Errorf("读取镜像头失败: %w", closeErr)
	}
	if !bytes.Equal(head, qcow2Magic) {
		return imageSpec{}, errors.New("镜像不是有效的 qcow2 文件（文件头魔数不匹配）")
	}
	spec, err := r.imageSpecOf(ctx, path)
	if err != nil {
		return imageSpec{}, fmt.Errorf("校验镜像格式失败: %w", err)
	}
	if spec.Format != "qcow2" || spec.VirtualBytes <= 0 {
		return imageSpec{}, errors.New("镜像不是有效的 qcow2 文件")
	}
	return spec, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
