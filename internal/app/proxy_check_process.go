package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
)

const proxyCheckWorkerArg = "--internal-proxy-health-worker"

// Xray transports maintain process-global connection caches (not all implement Close).
// A short-lived copy of this binary gives manual probes a hard cleanup boundary without
// touching generation traffic. Links travel over stdin, never argv, env, disk or logs.
func verifyXrayProcess(ctx context.Context, link string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	input, _ := json.Marshal(link)
	cmd := exec.CommandContext(ctx, exe, proxyCheckWorkerArg)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stderr = io.Discard
	var output bytes.Buffer
	cmd.Stdout = &output
	if err = cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("xray 测活进程失败")
	}
	var result struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal(output.Bytes(), &result) != nil || !result.OK {
		return errors.New("xray 隧道或 TLS 握手失败")
	}
	return nil
}

func runProxyHealthWorker() {
	var link string
	if json.NewDecoder(io.LimitReader(os.Stdin, proxyImportMaxBytes)).Decode(&link) != nil || !isXrayProxy(link) {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]bool{"ok": false})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), proxyVerifyTimeout)
	defer cancel()
	// Do not recurse into verifyXrayProcess. Exiting this process closes transport globals too.
	c, err := dialXrayCheck(ctx, link, proxyProbeTarget)
	if err == nil {
		defer c.Close()
		err = verifyProxyTLS(ctx, c)
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]bool{"ok": err == nil})
}
