package buildinfo

// Version 是被控端版本号，默认值与仓库当前发布版本一致；
// 可通过 -ldflags "-X github.com/starloft/starloft-server-agent/internal/buildinfo.Version=x.y.z" 覆盖。
var Version = "1.3.0"
