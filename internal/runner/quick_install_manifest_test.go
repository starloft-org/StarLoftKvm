package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 逐文件下载兜底清单必须覆盖全部编译所需 Go 源文件，避免 GitHub 归档失败时安装包缺少新文件。
func TestQuickInstallFileManifestIncludesAllGoSources(t *testing.T) {
	_, current, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件")
	}
	root := filepath.Join(filepath.Dir(current), "..", "..")
	script, err := os.ReadFile(filepath.Join(root, "scripts", "quick-install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := make(map[string]bool)
	inList := false
	for _, line := range strings.Split(string(script), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "FILES=(" {
			inList = true
			continue
		}
		if inList && trimmed == ")" {
			break
		}
		if inList && trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			manifest[trimmed] = true
		}
	}
	if len(manifest) == 0 {
		t.Fatal("未解析到 quick-install.sh 的 FILES 清单")
	}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if !manifest[rel] {
				t.Errorf("quick-install.sh 的 FILES 缺少 Go 源文件: %s", rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
