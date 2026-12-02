package factory

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func maintainTunnel(ctx context.Context, settings sshConfig, target string, report func(string)) {
	for ctx.Err() == nil {
		report("正在連線到 " + settings.Host)
		connected, err := forwardTunnel(ctx, settings, target, report)
		if ctx.Err() != nil {
			return
		}
		if !connected {
			report("連線失敗 · " + err.Error())
			return
		}
		report("連線中斷，5 秒後重試 · " + err.Error())
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

func forwardTunnel(ctx context.Context, settings sshConfig, target string, report func(string)) (bool, error) {
	key, err := os.ReadFile(settings.IdentityFile)
	if err != nil {
		return false, fmt.Errorf("無法讀取工位私鑰 %s: %w", filepath.Base(settings.IdentityFile), err)
	}
	signer, err := ssh.ParsePrivateKey(key)
	clear(key)
	if err != nil {
		return false, fmt.Errorf("工位私鑰須可直接載入: %w", err)
	}
	verify, err := knownhosts.New(settings.KnownHosts)
	if err != nil {
		return false, fmt.Errorf("無法讀取或解析 known_hosts: %w", err)
	}
	address := net.JoinHostPort(settings.Host, strconv.Itoa(settings.Port))
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(12 * time.Second))
	clientConn, channels, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User: settings.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: verify,
	})
	if err != nil {
		return false, fmt.Errorf("SSH 驗證失敗，請核對工位私鑰、帳號與主機公鑰: %w", err)
	}
	client := ssh.NewClient(clientConn, channels, requests)
	defer client.Close()
	remote := net.JoinHostPort("127.0.0.1", strconv.Itoa(settings.RemotePort))
	forwarded, err := client.Listen("tcp", remote)
	if err != nil {
		return false, fmt.Errorf("無法在遠端開啟 %s，請核對埠是否被占用或被 SSH 主機限制: %w", remote, err)
	}
	_ = conn.SetDeadline(time.Time{})
	active, cancel := context.WithCancel(ctx)
	defer cancel()
	go keepAlive(active, client, conn)
	report("轉送已建立 · " + settings.Host + " / " + remote)
	connections := make(chan struct{}, 16)
	for {
		incoming, err := forwarded.Accept()
		if err != nil {
			return true, err
		}
		select {
		case connections <- struct{}{}:
			go func() {
				defer func() { <-connections }()
				bridge(active, incoming, target)
			}()
		default:
			_ = incoming.Close()
		}
	}
}

func keepAlive(ctx context.Context, client *ssh.Client, conn net.Conn) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
			if err != nil {
				_ = conn.Close()
				return
			}
			_ = conn.SetDeadline(time.Time{})
		}
	}
}

func bridge(ctx context.Context, incoming net.Conn, target string) {
	defer incoming.Close()
	dialer := net.Dialer{Timeout: 3 * time.Second}
	local, err := dialer.DialContext(ctx, "tcp4", target)
	if err != nil {
		return
	}
	defer local.Close()
	stop := context.AfterFunc(ctx, func() { _ = local.Close(); _ = incoming.Close() })
	defer stop()
	copyHalf := func(to, from net.Conn) {
		_, err := io.Copy(to, from)
		if half, ok := to.(interface{ CloseWrite() error }); ok && err == nil {
			_ = half.CloseWrite()
		} else {
			_ = to.Close()
		}
	}
	done := make(chan struct{})
	go func() { copyHalf(incoming, local); close(done) }()
	copyHalf(local, incoming)
	<-done
}
