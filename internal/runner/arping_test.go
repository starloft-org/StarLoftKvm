package runner

import (
	"context"
	"strings"
	"testing"
)

// 15：iputils arping -D 的退出码语义：0 空闲、1 冲突、其它为工具错误。
func TestArpingConclusion(t *testing.T) {
	cases := []struct {
		code     int
		conflict bool
		wantErr  bool
	}{
		{code: 0, conflict: false, wantErr: false},
		{code: 1, conflict: true, wantErr: false},
		{code: 2, wantErr: true},
		{code: 4, wantErr: true},
		{code: -1, wantErr: true}, // 被信号终止或无法执行
	}
	for _, item := range cases {
		conflict, err := arpingConclusion(item.code)
		if item.wantErr {
			if err == nil {
				t.Errorf("退出码 %d 应报告工具错误", item.code)
			}
			continue
		}
		if err != nil {
			t.Errorf("退出码 %d 不应报错: %v", item.code, err)
		}
		if conflict != item.conflict {
			t.Errorf("退出码 %d 结论应为 conflict=%v，实际 %v", item.code, item.conflict, conflict)
		}
	}
}

// 15：只有 iputils-arping 才有 -D 语义。
func TestArpingVersionSupported(t *testing.T) {
	if !arpingVersionSupported("arping utility, iputils-s20210722") {
		t.Fatal("iputils 输出应被识别")
	}
	if arpingVersionSupported("ARPing 2.24, by Thomas Habets") {
		t.Fatal("其它实现的 arping 必须被拒绝")
	}
}

// 15：空闲地址通过、已占用地址拒绝、工具错误单独报告。
func TestCheckIPAvailable(t *testing.T) {
	cases := []struct {
		name        string
		version     string
		runErr      error
		wantErr     bool
		wantContain string
	}{
		{name: "空闲地址", version: "arping utility, iputils-s20210722\n", runErr: nil},
		{name: "地址冲突", version: "arping utility, iputils-s20210722\n", runErr: fakeExitError{code: 1}, wantErr: true, wantContain: "已有应答"},
		{name: "工具错误", version: "arping utility, iputils-s20210722\n", runErr: fakeExitError{code: 2}, wantErr: true, wantContain: "工具错误"},
		{name: "非 iputils", version: "ARPing 2.24\n", runErr: nil, wantErr: true, wantContain: "iputils-arping"},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			f := newFakeHost()
			f.arpingVersion = item.version
			f.arpingErr = item.runErr
			r, _ := newFakeRunner(t, f, nil)
			err := r.checkIPAvailable(context.Background(), "203.0.113.60")
			if item.wantErr {
				if err == nil || !strings.Contains(err.Error(), item.wantContain) {
					t.Fatalf("期望错误包含 %q，实际 %v", item.wantContain, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("空闲地址应通过: %v", err)
			}
		})
	}
}

// 15：能力自检只执行一次。
func TestArpingCapabilityCheckedOnce(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	for i := 0; i < 3; i++ {
		if err := r.checkIPAvailable(context.Background(), "203.0.113.61"); err != nil {
			t.Fatalf("空闲地址应通过: %v", err)
		}
	}
	if got := f.called("arping -V"); got != 1 {
		t.Fatalf("能力自检只应执行一次，实际 %d 次", got)
	}
}
