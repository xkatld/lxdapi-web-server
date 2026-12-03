package lxc

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"lxdapi/pkg/logger"
)

func TestDNS_rejects_invalid_entries_before_writing(t *testing.T) {
	client := &Client{run_command: func(context.Context, string, ...string) (string, error) {
		t.Fatal("无效地址不应执行容器命令")
		return "", nil
	}}
	for _, servers := range [][]string{nil, {"192.0.2.1", "2001:db8::1!"}, {"192.0.2.1\n"}, {"192.0.2.1%eth0"}} {
		if err := client.SetContainerDNS(context.Background(), "demo", servers); err == nil {
			t.Fatal("无效地址未被拦截")
		}
	}
}

func TestDNS_writes_valid_addresses_via_standard_input(t *testing.T) {
	called := false
	client := &Client{run_command: func(_ context.Context, input string, args ...string) (string, error) {
		called = true
		expected := []string{"exec", "demo", "--mode=non-interactive", "--", "tee", "/etc/resolv.conf"}
		if !slices.Equal(args, expected) || input != "nameserver 192.0.2.1\nnameserver 2001:db8::1\n" {
			t.Fatalf("解析器配置写入不匹配: %v %q", args, input)
		}
		return "", nil
	}}
	if err := client.SetContainerDNS(context.Background(), "demo", []string{"192.0.2.1", "2001:db8::1"}); err != nil || !called {
		t.Fatalf("合法地址写入失败: %v", err)
	}
}

func TestSecurity_config_keeps_backend_error(t *testing.T) {
	backend_err := errors.New("配置未生效")
	client := &Client{run_command: func(_ context.Context, _ string, args ...string) (string, error) {
		expected := []string{"config", "set", "demo", "security.privileged=false", "security.nesting=false"}
		if !slices.Equal(args, expected) {
			t.Fatalf("安全设置未在同一命令提交: %v", args)
		}
		return "", backend_err
	}}
	disabled := false
	err := client.UpdateContainerConfig(context.Background(), "demo", 0, "", "", "", "", "", "", "", 0, &disabled, nil, &disabled)
	if !errors.Is(err, backend_err) {
		t.Fatalf("底层错误丢失: %v", err)
	}
}

func TestContainer_image_boundary(t *testing.T) {
	logger.Init("release", false)
	var calls [][]string
	client := &Client{run_command: func(_ context.Context, _ string, args ...string) (string, error) {
		calls = append(calls, args)
		return "", nil
	}}
	ctx := context.Background()
	for _, image := range []string{"", "-invalid", "local:sample image", "images:debian/../test"} {
		if client.CreateContainer(ctx, "demo", image) == nil || client.RebuildContainer(ctx, "demo", image) == nil {
			t.Fatalf("无效镜像未被拦截: %q", image)
		}
	}
	if len(calls) != 0 {
		t.Fatal("无效镜像触发了容器命令")
	}
	image := "local:" + strings.Repeat("a", 64)
	if err := client.CreateContainer(ctx, "demo", image); err != nil {
		t.Fatal(err)
	}
	if err := client.RebuildContainer(ctx, "demo", "images:debian/12"); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || len(calls[0]) < 3 || !reflect.DeepEqual(calls[0][:3], []string{"init", image, "demo"}) ||
		!slices.Equal(calls[1], []string{"rebuild", "images:debian/12", "demo", "--force"}) {
		t.Fatalf("合法镜像命令不匹配: %v", calls)
	}
}
