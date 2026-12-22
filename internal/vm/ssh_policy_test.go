// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestManagedSSHBaselineParsesWithOpenSSH(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		if _, err := os.Stat("/usr/sbin/sshd"); err != nil {
			t.Skip("OpenSSH server is not installed")
		}
		sshd = "/usr/sbin/sshd"
	}
	dir := t.TempDir()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(privateKey, "test")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "host_key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "sshd_config")
	baseline := fmt.Sprintf("Ciphers %s\nKexAlgorithms %s\nMACs %s\n", managedSSHCiphers, managedSSHKEX, managedSSHMACs)
	if err := os.WriteFile(configPath, []byte(baseline), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(sshd, "-T", "-f", configPath, "-h", keyPath).CombinedOutput()
	if err != nil {
		t.Fatalf("sshd rejected baseline: %v: %s", err, output)
	}
	for _, line := range strings.Split(strings.TrimSpace(strings.ToLower(baseline)), "\n") {
		if !strings.Contains(strings.ToLower(string(output)), line+"\n") {
			t.Errorf("effective sshd configuration is missing %q", line)
		}
	}
}

func TestSSHInspectNegotiatesManagedBaselineWithoutRemoteCommands(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	signer := testSSHSigner(t)
	host, port := startInspectSSHServer(t, signer)
	if err := TrustHostKey(host, port, signer.PublicKey()); err != nil {
		t.Fatal(err)
	}
	validator := SSHValidator{Timeout: 5 * time.Second}
	details, err := validator.Inspect(t.Context(), host, port, "ubuntu", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	if details.HostKeyFingerprint != ssh.FingerprintSHA256(signer.PublicKey()) || details.HostKey != ssh.KeyAlgoED25519 {
		t.Fatalf("unexpected host key details: %#v", details)
	}
	if !containsSSHAlgorithm(managedSSHKEX, details.KeyExchange) {
		t.Fatalf("KEX outside managed baseline: %s", details.KeyExchange)
	}
	for _, direction := range []SSHDirectionDetails{details.ClientToServer, details.ServerToClient} {
		if !containsSSHAlgorithm(managedSSHCiphers, direction.Cipher) || direction.MAC != "" {
			t.Errorf("expected AEAD cipher with implicit MAC: %#v", direction)
		}
	}
}

func TestSSHInspectRejectsUnexpectedPinnedHostKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	host, port := startInspectSSHServer(t, testSSHSigner(t))
	if err := TrustHostKey(host, port, testSSHSigner(t).PublicKey()); err != nil {
		t.Fatal(err)
	}
	details, err := (SSHValidator{Timeout: 5 * time.Second}).Inspect(t.Context(), host, port, "ubuntu", "test-password")
	if err == nil || !strings.Contains(err.Error(), "key mismatch") {
		t.Fatalf("Inspect() = %#v, %v; want host key mismatch", details, err)
	}
	if details != (SSHTransportDetails{}) {
		t.Fatal("failed handshake returned successful transport details")
	}
}

func TestManagedSSHBaselineRejectsNonAEADCipher(t *testing.T) {
	signer := testSSHSigner(t)
	host, port := startInspectSSHServer(t, signer)
	client, err := ssh.Dial("tcp", targetAddress(host, port), &ssh.ClientConfig{
		Config:          ssh.Config{Ciphers: []string{"aes128-ctr"}},
		User:            "ubuntu",
		Auth:            []ssh.AuthMethod{ssh.Password("test-password")},
		HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if client != nil {
		_ = client.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "no common algorithm") {
		t.Fatalf("connection using disallowed cipher returned %v", err)
	}
}

func TestTrustHostKeyValidatesAddresses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	key := testSSHSigner(t).PublicKey()
	for _, host := range []string{"", "vm\nother", "*.example", "vm,other", "|1|hash", "[::1]"} {
		if err := TrustHostKey(host, 22, key); err == nil {
			t.Errorf("accepted invalid host %q", host)
		}
	}
	for _, port := range []int{-1, 0, 65536} {
		if err := TrustHostKey("vm.example", port, key); err == nil {
			t.Errorf("accepted invalid port %d", port)
		}
	}
	if err := TrustHostKey("::1", 2222, key); err != nil {
		t.Fatalf("IPv6 pin failed: %v", err)
	}
	if err := managedHostKeyCallback()("[::1]:2222", pinnedSSHAddress("[::1]:2222"), key); err != nil {
		t.Fatalf("IPv6 verification failed: %v", err)
	}
}

func containsSSHAlgorithm(list, algorithm string) bool {
	for _, candidate := range strings.Split(list, ",") {
		if candidate == algorithm {
			return true
		}
	}
	return false
}

func testSSHSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func startInspectSSHServer(t *testing.T, signers ...ssh.Signer) (string, int) {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	serverConfig := &ssh.ServerConfig{
		Config: ssh.Config{
			Ciphers:      strings.Split(managedSSHCiphers, ","),
			KeyExchanges: strings.Split(managedSSHKEX, ","),
			MACs:         strings.Split(managedSSHMACs, ","),
		},
		PasswordCallback: func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if string(password) != "test-password" {
				return nil, fmt.Errorf("incorrect password")
			}
			return nil, nil
		},
	}
	for _, signer := range signers {
		serverConfig.AddHostKey(signer)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveInspectSSHConnection(t, listener, serverConfig)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Error("SSH test server did not shut down")
		}
	})
	address := listener.Addr().(*net.TCPAddr)
	return address.IP.String(), address.Port
}

func serveInspectSSHConnection(t *testing.T, listener net.Listener, config *ssh.ServerConfig) {
	t.Helper()
	connection, err := listener.Accept()
	if err != nil {
		return
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	server, channels, requests, err := ssh.NewServerConn(connection, config)
	if err != nil {
		return // Expected when a client rejects the pinned host key.
	}
	defer func() { _ = server.Close() }()
	go ssh.DiscardRequests(requests)
	for channel := range channels {
		accepted, channelRequests, err := channel.Accept()
		if err != nil {
			return
		}
		for request := range channelRequests {
			t.Errorf("diagnostic issued a remote request: %s", request.Type)
			_ = request.Reply(false, nil)
		}
		_ = accepted.Close()
	}
}

func TestSSHInspectHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (SSHValidator{}).Inspect(ctx, "localhost", 22, "user", "password")
	if err != context.Canceled {
		t.Fatalf("Inspect() error = %v, want context.Canceled", err)
	}
}

func TestSSHInspectPrefersPinnedKeyOnMultiKeyServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pinned := testSSHSigner(t)
	host, port := startInspectSSHServer(t, other, pinned)
	if err := TrustHostKey(host, port, pinned.PublicKey()); err != nil {
		t.Fatal(err)
	}
	details, err := (SSHValidator{Timeout: 5 * time.Second}).Inspect(t.Context(), host, port, "ubuntu", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	if details.HostKey != ssh.KeyAlgoED25519 || details.HostKeyFingerprint != ssh.FingerprintSHA256(pinned.PublicKey()) {
		t.Fatalf("did not negotiate pinned key: %#v", details)
	}
}
