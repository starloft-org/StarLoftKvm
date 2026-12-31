package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/starloft/starloft-server-agent/internal/agent"
	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/runner"
)

func main() {
	configPath := flag.String("config", "/home/agent/config.json", "配置文件路径")
	check := flag.Bool("check", false, "仅校验配置和宿主机依赖")
	flag.Parse()
	logger := log.New(os.Stdout, "server-agent ", log.Ldate|log.Ltime|log.LUTC)
	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Fatalf("配置错误: %v", err)
	}
	if err := preflight(cfg); err != nil {
		logger.Fatalf("宿主机预检失败: %v", err)
	}
	if *check {
		logger.Printf("配置和宿主机依赖校验通过")
		return
	}
	metadata, err := runner.NewMetadata(cfg.StateDir)
	if err != nil {
		logger.Fatalf("初始化状态目录: %v", err)
	}
	r := runner.New(cfg, metadata, logger)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := agent.New(cfg, r, logger).Run(ctx); err != nil {
		logger.Fatalf("Agent 退出: %v", err)
	}
}

func preflight(cfg config.Config) error {
	if os.Geteuid() != 0 {
		return os.ErrPermission
	}
	for _, name := range []string{"virsh", "virt-install", "qemu-img", "cloud-localds", "arping"} {
		if _, err := exec.LookPath(name); err != nil {
			return &missingCommand{name}
		}
	}
	// IP 冲突检测按 iputils-arping 的 -D 语义执行，其它实现的 arping 参数与退出码都不兼容。
	if err := runner.CheckArpingBinary(); err != nil {
		return err
	}
	for _, path := range []string{cfg.DiskDir, cfg.ImageDir, cfg.StateDir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
	}
	if _, err := os.Stat("/sys/class/net/" + cfg.Bridge + "/bridge"); err != nil {
		return err
	}
	return nil
}

type missingCommand struct{ name string }

func (e *missingCommand) Error() string { return "缺少命令: " + e.name }
