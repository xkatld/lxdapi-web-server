package lxc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"lxdapi/internal/core"
	"lxdapi/pkg/logger"
	"os/exec"
	"strings"
	"time"
)

type Client struct {
	socket      string
	timeout     time.Duration
	run_command func(context.Context, string, ...string) (string, error)
}

func NewClient() *Client {
	cfg := core.GlobalConfig.LXC
	return &Client{
		socket:  cfg.Socket,
		timeout: time.Duration(cfg.Timeout) * time.Second,
	}
}

func (c *Client) exec(ctx context.Context, args ...string) (string, error) {
	return c.exec_input(ctx, "", args...)
}

func (c *Client) exec_input(ctx context.Context, input string, args ...string) (string, error) {
	if c.run_command != nil {
		return c.run_command(ctx, input, args...)
	}
	cmd := exec.CommandContext(ctx, "lxc", args...)
	cmd.Stdin = strings.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	logger.Info("执行LXC命令: lxc %s", strings.Join(args, " "))

	err := cmd.Run()
	if err != nil {
		errMsg := stderr.String()
		if errMsg == "" {
			errMsg = err.Error()
		}
		logger.Error("LXC命令执行失败: %s", errMsg)
		return "", fmt.Errorf("%s", errMsg)
	}

	return stdout.String(), nil
}

func (c *Client) execJSON(ctx context.Context, result interface{}, args ...string) error {
	output, err := c.exec(ctx, append(args, "--format=json")...)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(output), result)
}
