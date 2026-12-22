// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/NOCA/internal/openrc"
	"github.com/NVIDIA/NOCA/internal/strutil"
)

func TestMain(m *testing.M) {
	openrc.Available = func() bool { return false } // tests choose the init system
	home, err := os.MkdirTemp("", "noca-vm-tests-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("HOME", home); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func TestNewManagerInitializesServiceDependencies(t *testing.T) {
	manager := NewManager(NewFileStore(filepath.Join(t.TempDir(), "vms.yaml")), &fakeMultipass{}, nil)

	if _, ok := manager.PlatformDetector.(SSHPlatformDetector); !ok {
		t.Fatalf("PlatformDetector = %T, want SSHPlatformDetector", manager.PlatformDetector)
	}
	packages, ok := manager.ServicePackages.(ServicePackageManager)
	if !ok {
		t.Fatalf("ServicePackages = %T, want ServicePackageManager", manager.ServicePackages)
	}
	if packages.CacheDir == "" {
		t.Fatal("ServicePackages.CacheDir is empty")
	}
	if packages.ReleaseAPIURL != DefaultServiceReleaseAPIURL {
		t.Fatalf("ReleaseAPIURL = %q, want %q", packages.ReleaseAPIURL, DefaultServiceReleaseAPIURL)
	}
	if packages.HTTPClient == nil {
		t.Fatal("HTTPClient is nil")
	}
	if _, ok := manager.ServiceInstaller.(RemoteServiceInstaller); !ok {
		t.Fatalf("ServiceInstaller = %T, want RemoteServiceInstaller", manager.ServiceInstaller)
	}
}

func TestAllocateNoVNCPortForIDAllocatesStableEphemeralPort(t *testing.T) {
	noVNCPortsMu.Lock()
	noVNCPorts = map[string]int{}
	noVNCPortsMu.Unlock()

	first, err := AllocateNoVNCPortForID("vm-alpha")
	if err != nil {
		t.Fatalf("AllocateNoVNCPortForID() error = %v", err)
	}
	second, err := AllocateNoVNCPortForID("vm-alpha")
	if err != nil {
		t.Fatalf("second AllocateNoVNCPortForID() error = %v", err)
	}
	if first != second {
		t.Fatalf("second port = %d, want stable port %d", second, first)
	}
	if first <= 0 || first > 65535 {
		t.Fatalf("port = %d, want valid TCP port", first)
	}
	other, err := AllocateNoVNCPortForID("vm-beta")
	if err != nil {
		t.Fatalf("other AllocateNoVNCPortForID() error = %v", err)
	}
	if other == first {
		t.Fatalf("vm-beta port = %d, want separately allocated port", other)
	}
	if got := MultipassDesktopWebURL("vm-alpha"); !strings.Contains(got, fmt.Sprintf("127.0.0.1:%d", first)) {
		t.Fatalf("MultipassDesktopWebURL() = %q, want allocated port %d", got, first)
	}
}

func TestAllocateNoVNCPortForIDRejectsEmptyID(t *testing.T) {
	if port, err := AllocateNoVNCPortForID(" "); err == nil {
		t.Fatalf("AllocateNoVNCPortForID() = %d, nil; want error", port)
	}
	if got := MultipassDesktopWebURL(""); got != "" {
		t.Fatalf("MultipassDesktopWebURL(empty) = %q, want empty", got)
	}
}

func assertMultipassNoVNCURL(t *testing.T, got string) {
	t.Helper()
	if !strings.HasPrefix(got, "http://127.0.0.1:") || !strings.HasSuffix(got, "/vnc.html?autoconnect=true&resize=scale") {
		t.Fatalf("DesktopWebURL = %q, want localhost noVNC URL", got)
	}
}

func TestManagerCreatePersistsValidatedMultipassVM(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		info: MultipassInfo{IPv4: "192.168.64.8"},
	}
	validator := &fakeValidator{}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}
	detector, packages, installer, _ := configureCreateServiceDeployment(t, manager, "linux-x86_64")

	record, err := manager.Create(context.Background(), CreateOptions{})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	assertCreatedMultipassRecord(t, record, validator)
	assertMultipassCreationCalls(t, mp, validator)
	assertMultipassProvisioningCommands(t, mp)
	assertMultipassCredentialArguments(t, mp, record.Password, record.DesktopPassword)
	assertMultipassCloudInit(t, mp)
	assertCreatedMultipassUsername(t, record)
	assertCreatedServiceDeployment(t, record, detector, packages, installer)
	assertCloudInitRemoved(t, mp.launchCloudInitPath)
	assertPersistedServiceToken(t, store, record)
}

func assertCreatedMultipassRecord(t *testing.T, record Record, validator *fakeValidator) {
	t.Helper()
	if record.ID != "vm-alpha" {
		t.Fatalf("record.ID = %q, want vm-alpha", record.ID)
	}
	if record.DisplayName != "vm-alpha" {
		t.Fatalf("record.DisplayName = %q, want vm-alpha", record.DisplayName)
	}
	if record.Kind != KindMultipass {
		t.Fatalf("record.Kind = %q, want %q", record.Kind, KindMultipass)
	}
	if record.Address != "192.168.64.8" {
		t.Fatalf("record.Address = %q, want %q", record.Address, "192.168.64.8")
	}
	if validator.lastTarget != "192.168.64.8:22" {
		t.Fatalf("validator.lastTarget = %q, want %q", validator.lastTarget, "192.168.64.8:22")
	}
}

func assertMultipassCreationCalls(t *testing.T, mp *fakeMultipass, validator *fakeValidator) {
	t.Helper()
	if mp.launchOpts.Name != defaultMultipassBaseName || mp.launchOpts.CPUs != defaultCreateCPUs || mp.launchOpts.Memory != defaultCreateMemory || mp.launchOpts.Disk != defaultCreateDisk {
		t.Fatalf("launchOpts = %#v, want placeholder defaults", mp.launchOpts)
	}
	if mp.launchOpts.CloudInitPath == "" {
		t.Fatalf("launchOpts.CloudInitPath is empty, want a real temp file path")
	}
	if got := strings.Join(mp.calls, ","); got != "check,state,launch,wait,exec,exec,exec,exec,exec,info,stop,clone,start,exec,exec,exec,exec,info" {
		t.Fatalf("call order = %q, want base provisioning followed by clone", got)
	}
	if got := strings.Join(validator.calls, ","); got != "validate,validate" {
		t.Fatalf("validator call order = %q, want base and cloned VM validation", got)
	}
	if got := len(mp.execs); got != 9 {
		t.Fatalf("len(execs) = %d, want base setup plus cloned VM credential rotation", got)
	}
}

func assertMultipassProvisioningCommands(t *testing.T, mp *fakeMultipass) {
	t.Helper()
	if got := mp.execs[0]; got.Name != defaultMultipassBaseName || !strings.Contains(got.Stdin, "apt-get") {
		t.Fatalf("exec call[0] = %#v, want guest desktop provisioning", got)
	}
	if got := mp.execs[3]; got.Name != defaultMultipassBaseName || !strings.Contains(got.Stdin, "chpasswd") {
		t.Fatalf("exec call[3] = %#v, want guest password setup", got)
	}
	if got := mp.execs[4]; got.Name != defaultMultipassBaseName || !strings.Contains(strings.Join(got.Args, " "), "PasswordAuthentication yes") || !strings.Contains(strings.Join(got.Args, " "), "KbdInteractiveAuthentication yes") {
		t.Fatalf("exec call[4] = %#v, want ssh password and keyboard-interactive auth enablement", got)
	}
	if got := mp.execs[5]; got.Name != "vm-alpha" || !strings.Contains(got.Stdin, "vncpasswd -f") {
		t.Fatalf("exec call[5] = %#v, want cloned VM VNC password setup", got)
	}
	if got := mp.execs[7]; got.Name != "vm-alpha" || !strings.Contains(got.Stdin, "chpasswd") {
		t.Fatalf("exec call[7] = %#v, want cloned VM SSH password setup", got)
	}
	if got := mp.execs[8]; got.Name != "vm-alpha" || !strings.Contains(strings.Join(got.Args, " "), "00-noca-password-auth.conf") {
		t.Fatalf("exec call[8] = %#v, want cloned VM SSH auth override", got)
	}
}

func assertMultipassCloudInit(t *testing.T, mp *fakeMultipass) {
	t.Helper()
	if !strings.Contains(mp.launchCloudInitContent, "#cloud-config") {
		t.Fatalf("launchCloudInitContent missing cloud-init header: %q", mp.launchCloudInitContent)
	}
	if strings.Contains(mp.launchCloudInitContent, "tigervnc-standalone-server") {
		t.Fatalf("launchCloudInitContent unexpectedly installs desktop packages during launch: %q", mp.launchCloudInitContent)
	}
}

func assertCreatedMultipassUsername(t *testing.T, record Record) {
	t.Helper()
	if record.Username != "ubuntu" {
		t.Fatalf("record.Username = %q, want ubuntu", record.Username)
	}
}

func assertCreatedServiceDeployment(t *testing.T, record Record, detector *fakePlatformDetector, packages *fakeServicePackages, installer *fakeServiceInstaller) {
	t.Helper()
	if record.ServicePlatform != "linux-x86_64" || record.NOCAServicesVersion != "0.0.60" || record.OS != "linux-x86_64" {
		t.Fatalf("record service metadata = %#v, want linux package deployment metadata", record)
	}
	if record.ServiceAuthToken == "" {
		t.Fatal("record.ServiceAuthToken is empty")
	}
	if detector.calls != 1 || packages.calls != 1 || installer.calls != 1 {
		t.Fatalf("deployment calls detector=%d packages=%d installer=%d, want one each", detector.calls, packages.calls, installer.calls)
	}
	if installer.lastServiceAuthToken != record.ServiceAuthToken {
		t.Fatalf("installer.lastServiceAuthToken = %q, want persisted token %q", installer.lastServiceAuthToken, record.ServiceAuthToken)
	}
	if record.ServiceTransport != ServiceTransportHTTPS || installer.lastServiceTLS == nil {
		t.Fatalf("service transport/TLS = %q/%v, want https/material", record.ServiceTransport, installer.lastServiceTLS)
	}
	if installer.lastConnection.Host != "192.168.64.8" || installer.lastConnection.Username != "ubuntu" || installer.lastConnection.Password != "secret123!" {
		t.Fatalf("installer.lastConnection = %#v, want created VM SSH connection", installer.lastConnection)
	}
}

func assertCloudInitRemoved(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cloud-init temp file still exists after Create(): %v", err)
	}
}

func assertPersistedServiceToken(t *testing.T, store *Store, record Record) {
	t.Helper()
	persisted, err := store.Get("vm-alpha")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if persisted.ServiceAuthToken != record.ServiceAuthToken {
		t.Fatalf("persisted.ServiceAuthToken = %q, want %q", persisted.ServiceAuthToken, record.ServiceAuthToken)
	}
}

func TestGuestSSHPasswordAuthCommandPrecedesCloudInitConfiguration(t *testing.T) {
	command := guestSSHPasswordAuthCommand()
	for _, want := range []string{
		"/etc/ssh/sshd_config.d/00-noca-password-auth.conf",
		"PasswordAuthentication yes",
		"KbdInteractiveAuthentication yes",
		"Ciphers " + managedSSHCiphers,
		"KexAlgorithms " + managedSSHKEX,
		"MACs " + managedSSHMACs,
		"sudo sshd -t",
		"sudo systemctl restart ssh",
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("command missing %q: %s", want, command)
		}
	}
}

func TestManagerCreateClonesStoppedBaseWithoutReprovisioning(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		state: MultipassStateStopped,
		info:  MultipassInfo{IPv4: "192.168.64.22"},
	}
	manager := &Manager{
		Store:     store,
		Multipass: mp,
		Validator: &fakeValidator{},
		Now:       func() time.Time { return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC) },
		PerformanceNow: sequenceTimeNow(t,
			time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC),
			time.Date(2026, 7, 27, 10, 0, 1, 200_000_000, time.UTC),
			time.Date(2026, 7, 27, 10, 0, 1, 200_000_000, time.UTC),
			time.Date(2026, 7, 27, 10, 0, 16, 0, time.UTC),
		),
		IDGenerator:       func() string { return "vm-clone" },
		PasswordGenerator: func() string { return "fresh-ssh-password" },
		VNCPassword:       "fresh-vnc-password",
	}
	_, packages, installer, status := configureCreateServiceDeployment(t, manager, "linux-x86_64")
	status.active = false

	var progress []CreateProgressEvent
	record, err := manager.Create(context.Background(), CreateOptions{
		NOCAServicesVersion: "0.0.66-dev-v29",
		Progress: func(event CreateProgressEvent) {
			progress = append(progress, event)
		},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	assertStoppedBaseClone(t, record, mp, packages, installer)
	assertStoppedBaseCloneProgress(t, progress)
}

func assertStoppedBaseClone(t *testing.T, record Record, mp *fakeMultipass, packages *fakeServicePackages, installer *fakeServiceInstaller) {
	t.Helper()
	assertMultipassCredentialArguments(t, mp, record.Password, record.DesktopPassword)
	if record.ID != "vm-clone" || record.Address != "192.168.64.22" {
		t.Fatalf("record = %#v, want cloned VM identity and address", record)
	}
	if got := strings.Join(mp.calls, ","); got != "check,state,clone,start,exec,exec,exec,exec,info" {
		t.Fatalf("multipass calls = %q, want clone/start without launch or stop", got)
	}
	if len(mp.cloneCalls) != 1 || mp.cloneCalls[0] != (cloneCall{Source: defaultMultipassBaseName, Name: "vm-clone"}) {
		t.Fatalf("cloneCalls = %#v", mp.cloneCalls)
	}
	if len(mp.startNames) != 1 || mp.startNames[0] != "vm-clone" {
		t.Fatalf("startNames = %#v, want vm-clone", mp.startNames)
	}
	if len(mp.execs) != 4 {
		t.Fatalf("execs = %#v, want VNC password, restart, SSH password, and SSH auth updates", mp.execs)
	}
	if command := mp.execs[0].Stdin; !strings.Contains(command, "vncpasswd -f") {
		t.Fatalf("first cloned VM command = %q, want VNC password rotation", command)
	}
	if command := strings.Join(mp.execs[3].Args, " "); !strings.Contains(command, "Ciphers "+managedSSHCiphers) {
		t.Fatalf("clone SSH configuration omitted managed baseline: %s", command)
	}
	if packages.calls != 0 || installer.calls != 0 || installer.refreshCalls != 1 {
		t.Fatalf("package/install/refresh calls = %d/%d/%d, want 0/0/1", packages.calls, installer.calls, installer.refreshCalls)
	}
	if record.NOCAServicesVersion != "0.0.66-dev-v29" {
		t.Fatalf("record.NOCAServicesVersion = %q", record.NOCAServicesVersion)
	}
}

func assertMultipassCredentialArguments(t *testing.T, mp *fakeMultipass, secrets ...string) {
	t.Helper()
	for _, call := range mp.execs {
		args := strings.Join(call.Args, " ")
		for _, secret := range secrets {
			if secret != "" && (strings.Contains(args, secret) || strings.Contains(args, base64.StdEncoding.EncodeToString([]byte(secret)))) {
				t.Fatal("multipass arguments contain a plaintext or encoded credential")
			}
		}
		if call.Stdin != "" && args != "bash -s" && args != "sudo -n bash -s" && args != "sudo -n bash -c "+desktopPublicStdinCommand {
			t.Fatal("credential script must be passed to bash on stdin")
		}
	}
}

func assertStoppedBaseCloneProgress(t *testing.T, progress []CreateProgressEvent) {
	t.Helper()
	for _, want := range []CreateProgressEvent{
		{Kind: CreateProgressStatistic, Stage: CreateProgressStagePrepareCloudInit, Message: "base VM creation: 0s (reused stopped noca-vm-base)"},
		{Kind: CreateProgressStatistic, Stage: CreateProgressStageCloneVM, Message: "clone VM: 1.2s"},
		{Kind: CreateProgressStatistic, Stage: CreateProgressStageCloneVM, Message: "start cloned VM: 14.8s"},
	} {
		if !containsProgressEvent(progress, want) {
			t.Fatalf("progress missing performance event %#v: %#v", want, progress)
		}
	}
}

func TestManagerCreateRejectsBaseThatIsNotStopped(t *testing.T) {
	mp := &fakeMultipass{state: MultipassStateRunning}
	manager := &Manager{
		Store:             NewFileStore(filepath.Join(t.TempDir(), "vms.yaml")),
		Multipass:         mp,
		Validator:         &fakeValidator{},
		IDGenerator:       func() string { return "vm-clone" },
		PasswordGenerator: func() string { return "secret" },
	}

	_, err := manager.Create(context.Background(), CreateOptions{})
	if err == nil || !strings.Contains(err.Error(), `base VM "noca-vm-base" must be stopped`) {
		t.Fatalf("Create() error = %v, want stopped-base error", err)
	}
	if got := strings.Join(mp.calls, ","); got != "check,state" {
		t.Fatalf("multipass calls = %q, want state check only", got)
	}
}

func TestManagerCreatePreservesCompletedBaseWhenFinalCloneFails(t *testing.T) {
	mp := &fakeMultipass{
		info:     MultipassInfo{IPv4: "192.168.64.8"},
		cloneErr: errors.New("clone failed"),
	}
	manager := &Manager{
		Store:             NewFileStore(filepath.Join(t.TempDir(), "vms.yaml")),
		Multipass:         mp,
		Validator:         &fakeValidator{},
		IDGenerator:       func() string { return "vm-clone" },
		PasswordGenerator: func() string { return "secret" },
		VNCPassword:       "vnc-secret",
	}
	configureCreateServiceDeployment(t, manager, "linux-x86_64")

	_, err := manager.Create(context.Background(), CreateOptions{})
	if err == nil || !strings.Contains(err.Error(), "clone failed") {
		t.Fatalf("Create() error = %v, want clone failure", err)
	}
	if len(mp.stopNames) != 1 || mp.stopNames[0] != defaultMultipassBaseName {
		t.Fatalf("stopNames = %#v, want completed base stopped", mp.stopNames)
	}
	if len(mp.deleteNames) != 0 {
		t.Fatalf("deleteNames = %#v, completed base should be preserved", mp.deleteNames)
	}
}

func TestManagerCreateStartsServicesOnCloneBuiltFromNewBase(t *testing.T) {
	mp := &fakeMultipass{
		infoByName: map[string]MultipassInfo{
			defaultMultipassBaseName: {IPv4: "192.168.64.8"},
			"vm-clone":               {IPv4: "192.168.64.9"},
		},
	}
	manager := &Manager{
		Store:     NewFileStore(filepath.Join(t.TempDir(), "vms.yaml")),
		Multipass: mp,
		Validator: &fakeValidator{},
		PerformanceNow: sequenceTimeNow(t,
			time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC),
			time.Date(2026, 7, 27, 10, 12, 3, 400_000_000, time.UTC),
			time.Date(2026, 7, 27, 10, 12, 3, 400_000_000, time.UTC),
			time.Date(2026, 7, 27, 10, 12, 4, 600_000_000, time.UTC),
			time.Date(2026, 7, 27, 10, 12, 4, 600_000_000, time.UTC),
			time.Date(2026, 7, 27, 10, 12, 19, 400_000_000, time.UTC),
		),
		IDGenerator:       func() string { return "vm-clone" },
		PasswordGenerator: func() string { return "secret" },
		VNCPassword:       "vnc-secret",
	}
	_, _, installer, _ := configureCreateServiceDeployment(t, manager, "linux-x86_64")

	var progress []CreateProgressEvent
	record, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			progress = append(progress, event)
		},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if installer.calls != 1 || installer.refreshCalls != 1 {
		t.Fatalf("installer install/refresh calls = %d/%d, want base install and clone restart", installer.calls, installer.refreshCalls)
	}
	if installer.lastConnection.Host != "192.168.64.9" {
		t.Fatalf("last service connection host = %q, want final clone", installer.lastConnection.Host)
	}
	if record.Address != "192.168.64.9" || record.ID != "vm-clone" {
		t.Fatalf("record = %#v, want final clone identity", record)
	}
	for _, want := range []CreateProgressEvent{
		{Kind: CreateProgressStatistic, Stage: CreateProgressStagePrepareCloudInit, Message: "base VM creation: 12m3.4s"},
		{Kind: CreateProgressStatistic, Stage: CreateProgressStageCloneVM, Message: "clone VM: 1.2s"},
		{Kind: CreateProgressStatistic, Stage: CreateProgressStageCloneVM, Message: "start cloned VM: 14.8s"},
	} {
		if !containsProgressEvent(progress, want) {
			t.Fatalf("progress missing performance event %#v: %#v", want, progress)
		}
	}
}

func TestManagerCreatePersistsDesktopMetadata(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
	validator := &fakeValidator{}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 14, 9, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "ssh-secret" },
		VNCPassword:       "vnc-secret",
	}
	configureCreateServiceDeployment(t, manager, "linux-x86_64")

	record, err := manager.Create(context.Background(), CreateOptions{})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if record.DesktopType != "vnc" || record.DesktopHost != "192.168.64.8" || record.DesktopPort != defaultVNCPort || record.DesktopPassword != "vnc-secret" {
		t.Fatalf("record desktop metadata = %#v, want populated VNC fields", record)
	}
	assertMultipassNoVNCURL(t, record.DesktopWebURL)

	persisted, err := store.Get("vm-alpha")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if persisted.DesktopType != "vnc" || persisted.DesktopHost != "192.168.64.8" || persisted.DesktopPort != defaultVNCPort || persisted.DesktopPassword != "vnc-secret" {
		t.Fatalf("persisted desktop metadata = %#v, want populated VNC fields", persisted)
	}
	assertMultipassNoVNCURL(t, persisted.DesktopWebURL)
}

func TestManagerCreateDoesNotUseLegacyServiceBinaryCopy(t *testing.T) {
	cases := []string{"empty", "nonexistent"}

	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
			mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
			manager := &Manager{
				Store:             store,
				Multipass:         mp,
				Validator:         &fakeValidator{},
				Now:               func() time.Time { return time.Date(2026, 4, 14, 9, 0, 0, 0, time.UTC) },
				IDGenerator:       func() string { return "vm-alpha" },
				PasswordGenerator: func() string { return "secret123!" },
				VNCPassword:       "vnc-secret",
			}
			configureCreateServiceDeployment(t, manager, "linux-x86_64")

			var progress []CreateProgressEvent
			record, err := manager.Create(context.Background(), CreateOptions{
				Progress: func(event CreateProgressEvent) {
					progress = append(progress, event)
				},
			})
			if err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			if record.ID != "vm-alpha" {
				t.Fatalf("record.ID = %q, want vm-alpha", record.ID)
			}
			if got := strings.Join(mp.calls, ","); got != "check,state,launch,wait,exec,exec,exec,exec,exec,info,stop,clone,start,exec,exec,exec,exec,info" {
				t.Fatalf("call order = %q, want service transfer skipped", got)
			}
		})
	}
}

func TestManagerCreateGeneratesVNCPasswordWhenUnset(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
	validator := &fakeValidator{}
	generatedPasswords := []string{"ssh-secret-0001", "vnc-secret-0002"}
	var generatorCalls []string
	manager := &Manager{
		Store:     store,
		Multipass: mp,
		Validator: validator,
		Now:       func() time.Time { return time.Date(2026, 4, 14, 9, 30, 0, 0, time.UTC) },
		IDGenerator: func() string {
			generatorCalls = append(generatorCalls, "id")
			return "vm-alpha"
		},
		PasswordGenerator: func() string {
			generatorCalls = append(generatorCalls, "password")
			if len(generatedPasswords) == 0 {
				t.Fatal("PasswordGenerator called too many times")
			}
			next := generatedPasswords[0]
			generatedPasswords = generatedPasswords[1:]
			return next
		},
	}
	configureCreateServiceDeployment(t, manager, "linux-x86_64")

	record, err := manager.Create(context.Background(), CreateOptions{})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if record.Password != "ssh-secret-0001" {
		t.Fatalf("record.Password = %q, want ssh-secret-0001", record.Password)
	}
	if record.DesktopPassword != "vnc-secret-0002" {
		t.Fatalf("record.DesktopPassword = %q, want vnc-secret-0002", record.DesktopPassword)
	}
	if len(generatedPasswords) != 0 {
		t.Fatalf("PasswordGenerator was not used for both SSH and VNC passwords; remaining = %#v", generatedPasswords)
	}
	if got := strings.Join(generatorCalls, ","); got != "id,password,password" {
		t.Fatalf("generator call order = %q, want id,password,password", got)
	}
}

func TestManagerCreateReportsProgressStages(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		info: MultipassInfo{IPv4: "192.168.64.8"},
	}
	validator := &fakeValidator{}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}
	configureCreateServiceDeployment(t, manager, "linux-x86_64")

	var progress []CreateProgressEvent
	_, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			progress = append(progress, event)
		},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	wantOrdered := []CreateProgressEvent{
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageCheckMultipass, Message: "checking Multipass availability"},
		{Kind: CreateProgressMilestone, Stage: CreateProgressStagePrepareCloudInit, Message: "preparing cloud-init for noca-vm-base"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageLaunchVM, Message: "launching Multipass base VM noca-vm-base (this can take several minutes on first boot)"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageLaunchVM, Message: "launch complete for noca-vm-base"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageProvisionGuest, Message: "provisioning desktop and tools inside noca-vm-base (this can take several minutes)"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageProvisionGuest, Message: "provisioned desktop and tools inside noca-vm-base"},
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageDiscoverIP, Message: "discovering IP address for noca-vm-base"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageValidateSSH, Message: "validating SSH connectivity to 192.168.64.8:22"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageValidateSSH, Message: "validated SSH connectivity to 192.168.64.8:22"},
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageDeployServices, Message: "detecting target platform over SSH"},
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageDeployServices, Message: "resolving NOCA services package (platform=linux-x86_64, version=latest)"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageDeployServices, Message: "installing NOCA services package on 192.168.64.8:22"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageDeployServices, Message: "NOCA services package deployed"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageCloneVM, Message: "stopping completed Multipass base VM noca-vm-base"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageCloneVM, Message: "cloned and started Multipass VM vm-alpha"},
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageSaveRegistry, Message: "saving VM vm-alpha to the local registry"},
	}
	if !containsOrderedProgressSubsequence(progress, wantOrdered) {
		t.Fatalf("progress missing ordered subsequence %#v: %#v", wantOrdered, progress)
	}
}

func TestManagerCreatePassesRequestedServiceVersionToPackages(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         &fakeValidator{},
		Now:               func() time.Time { return time.Date(2026, 5, 19, 10, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}
	_, packages, _, _ := configureCreateServiceDeployment(t, manager, "linux-arm64")

	record, err := manager.Create(context.Background(), CreateOptions{
		NOCAServicesVersion: "0.0.77",
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if packages.lastPlatform != "linux-arm64" {
		t.Fatalf("packages.lastPlatform = %q, want linux-arm64", packages.lastPlatform)
	}
	if packages.lastVersion != "0.0.77" {
		t.Fatalf("packages.lastVersion = %q, want 0.0.77", packages.lastVersion)
	}
	if record.ServicePlatform != "linux-arm64" {
		t.Fatalf("record.ServicePlatform = %q, want linux-arm64", record.ServicePlatform)
	}
}

func TestManagerCreateDevelopmentWithoutBaseKeepsBaseUntouched(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         &fakeValidator{},
		Now:               func() time.Time { return time.Date(2026, 5, 19, 10, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}
	_, packages, _, _ := configureCreateServiceDeployment(t, manager, "linux-arm64")

	record, err := manager.Create(context.Background(), CreateOptions{
		NOCAServicesVersion: "controllers-dev-1.2.3",
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if packages.lastPlatform != "linux-arm64" {
		t.Fatalf("packages.lastPlatform = %q, want linux-arm64", packages.lastPlatform)
	}
	if packages.lastVersion != "controllers-dev-1.2.3" {
		t.Fatalf("packages.lastVersion = %q, want controllers-dev-1.2.3", packages.lastVersion)
	}
	if record.ServicePlatform != "linux-arm64" {
		t.Fatalf("record.ServicePlatform = %q, want linux-arm64", record.ServicePlatform)
	}

	if mp.launchOpts.Name != "vm-alpha" || len(mp.cloneCalls) != 0 || len(mp.stopNames) != 0 {
		t.Fatalf("development creation touched reusable base: launch=%s clones=%v stops=%v", mp.launchOpts.Name, mp.cloneCalls, mp.stopNames)
	}
}

func TestManagerCreateReportsStructuredProgressEvents(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
	validator := &fakeValidator{}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}
	configureCreateServiceDeployment(t, manager, "linux-x86_64")

	var got []CreateProgressEvent

	_, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			got = append(got, event)
		},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if len(got) == 0 {
		t.Fatal("got no progress events")
	}
	for i, event := range got {
		if event.Kind == "" {
			t.Fatalf("progress event[%d] missing kind: %#v", i, event)
		}
		if event.Stage == "" {
			t.Fatalf("progress event[%d] missing stage: %#v", i, event)
		}
		if event.Message == "" {
			t.Fatalf("progress event[%d] missing message: %#v", i, event)
		}
	}

	required := []CreateProgressEvent{
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageCheckMultipass, Message: "checking Multipass availability"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageLaunchVM, Message: "launching Multipass base VM noca-vm-base (this can take several minutes on first boot)"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageLaunchVM, Message: "launch complete for noca-vm-base"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageProvisionGuest, Message: "provisioning desktop and tools inside noca-vm-base (this can take several minutes)"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageProvisionGuest, Message: "provisioned desktop and tools inside noca-vm-base"},
		{Kind: CreateProgressStart, Stage: CreateProgressStageValidateSSH, Message: "validating SSH connectivity to 192.168.64.8:22"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageValidateSSH, Message: "validated SSH connectivity to 192.168.64.8:22"},
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageDeployServices, Message: "detecting target platform over SSH"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageDeployServices, Message: "NOCA services package deployed"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageCloneVM, Message: "cloned and started Multipass VM vm-alpha"},
		{Kind: CreateProgressMilestone, Stage: CreateProgressStageSaveRegistry, Message: "saving VM vm-alpha to the local registry"},
	}
	for _, want := range required {
		if !containsProgressEvent(got, want) {
			t.Fatalf("progress event missing %#v: %#v", want, got)
		}
	}

	for _, kind := range []CreateProgressKind{
		CreateProgressMilestone,
		CreateProgressDetail,
		CreateProgressStart,
		CreateProgressFinish,
	} {
		if !containsProgressKind(got, kind) {
			t.Fatalf("progress events missing kind %q: %#v", kind, got)
		}
	}
}

func TestManagerCreateEmitsDetailEventsForVerboseDiagnostics(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
	validator := &fakeValidator{}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}
	configureCreateServiceDeployment(t, manager, "linux-x86_64")

	var details []CreateProgressEvent
	_, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			if event.Kind == CreateProgressDetail {
				details = append(details, event)
			}
		},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	wantDetails := []CreateProgressEvent{
		{Kind: CreateProgressDetail, Stage: CreateProgressStagePrepareCloudInit, Message: "cloud-init temp file: " + mp.launchCloudInitPath},
		{Kind: CreateProgressDetail, Stage: CreateProgressStageDiscoverIP, Message: "resolved IP address: 192.168.64.8"},
		{Kind: CreateProgressDetail, Stage: CreateProgressStageDeployServices, Message: "target platform detected: linux-x86_64"},
		{Kind: CreateProgressDetail, Stage: CreateProgressStageDeployServices, Message: "NOCA services package resolved: noca-controllers-linux-x86_64-v0.0.60.tar.gz"},
	}
	for _, want := range wantDetails {
		if !containsProgressEvent(details, want) {
			t.Fatalf("detail events missing %#v: %#v", want, details)
		}
	}
}

func TestManagerCreateEmitsCleanupProgressWhenRollbackSucceeds(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.8"}}
	validator := &fakeValidator{err: errors.New("ssh failed")}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}

	var progress []CreateProgressEvent
	_, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			progress = append(progress, event)
		},
	})
	if err == nil {
		t.Fatal("Create() error = nil, want validation failure")
	}

	wantCleanup := []CreateProgressEvent{
		{Kind: CreateProgressStart, Stage: CreateProgressStageCleanupVM, Message: "create failed; cleaning up Multipass VM noca-vm-base"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageCleanupVM, Message: "cleaned up Multipass VM noca-vm-base"},
	}
	if !containsOrderedProgressSubsequence(progress, wantCleanup) {
		t.Fatalf("cleanup progress missing ordered subsequence %#v: %#v", wantCleanup, progress)
	}
}

func TestManagerCreateEmitsCleanupFailureDetailWhenRollbackDeleteFails(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		info:      MultipassInfo{IPv4: "192.168.64.8"},
		deleteErr: errors.New("delete failed"),
	}
	validator := &fakeValidator{err: errors.New("ssh failed")}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}

	var progress []CreateProgressEvent
	_, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			progress = append(progress, event)
		},
	})
	if err == nil {
		t.Fatal("Create() error = nil, want validation failure")
	}

	wantCleanup := []CreateProgressEvent{
		{Kind: CreateProgressStart, Stage: CreateProgressStageCleanupVM, Message: "create failed; cleaning up Multipass VM noca-vm-base"},
		{Kind: CreateProgressDetail, Stage: CreateProgressStageCleanupVM, Message: "failed to clean up Multipass VM noca-vm-base: delete failed"},
	}
	if !containsOrderedProgressSubsequence(progress, wantCleanup) {
		t.Fatalf("cleanup progress missing ordered subsequence %#v: %#v", wantCleanup, progress)
	}
}

func TestManagerCreateCleansUpLaunchFailureWhenInstanceWasPartiallyCreated(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		launchErr: errors.New("timed out waiting for vm-alpha to launch"),
	}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         &fakeValidator{},
		Now:               func() time.Time { return time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}

	var progress []CreateProgressEvent
	_, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			progress = append(progress, event)
		},
	})
	if err == nil {
		t.Fatal("Create() error = nil, want launch failure")
	}
	if !mp.deleteCalled {
		t.Fatal("deleteCalled = false, want cleanup after launch failure")
	}
	if got := mp.deleteNames; len(got) != 1 || got[0] != defaultMultipassBaseName {
		t.Fatalf("deleteNames = %#v, want cleanup for %s", got, defaultMultipassBaseName)
	}

	wantCleanup := []CreateProgressEvent{
		{Kind: CreateProgressStart, Stage: CreateProgressStageCleanupVM, Message: "create failed; cleaning up Multipass VM noca-vm-base"},
		{Kind: CreateProgressFinish, Stage: CreateProgressStageCleanupVM, Message: "cleaned up Multipass VM noca-vm-base"},
	}
	if !containsOrderedProgressSubsequence(progress, wantCleanup) {
		t.Fatalf("cleanup progress missing ordered subsequence %#v: %#v", wantCleanup, progress)
	}
}

func TestManagerCreateDeletesMultipassVMWhenValidationFails(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		info: MultipassInfo{IPv4: "192.168.64.8"},
	}
	validator := &fakeValidator{err: errors.New("ssh failed")}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}

	_, err := manager.Create(context.Background(), CreateOptions{})
	if err == nil {
		t.Fatal("Create() error = nil, want validation failure")
	}
	if got := mp.deleteNames; len(got) != 1 || got[0] != defaultMultipassBaseName {
		t.Fatalf("deletedNames = %#v, want [%s]", got, defaultMultipassBaseName)
	}
	records, loadErr := store.List()
	if loadErr != nil {
		t.Fatalf("List() error = %v", loadErr)
	}
	if len(records) != 0 {
		t.Fatalf("len(records) = %d, want 0", len(records))
	}
}

func TestManagerCreateRetriesSSHValidationUntilSuccess(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		info: MultipassInfo{IPv4: "192.168.64.8"},
	}
	validator := &fakeValidator{
		errs: []error{
			errors.New("ssh validate 192.168.64.8:22: ssh: unable to authenticate, attempted methods [none], no supported methods remain"),
			nil,
		},
	}
	manager := &Manager{
		Store:                   store,
		Multipass:               mp,
		Validator:               validator,
		Now:                     func() time.Time { return time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC) },
		IDGenerator:             func() string { return "vm-alpha" },
		PasswordGenerator:       func() string { return "secret123!" },
		VNCPassword:             "noca-vnc",
		SSHValidationAttempts:   2,
		SSHValidationRetryDelay: 0,
	}
	configureCreateServiceDeployment(t, manager, "linux-x86_64")

	var progress []CreateProgressEvent
	record, err := manager.Create(context.Background(), CreateOptions{
		Progress: func(event CreateProgressEvent) {
			progress = append(progress, event)
		},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if record.Address != "192.168.64.8" {
		t.Fatalf("record.Address = %q, want 192.168.64.8", record.Address)
	}
	if got := len(validator.calls); got != 3 {
		t.Fatalf("len(validator.calls) = %d, want 3 (base retry plus cloned VM validation)", got)
	}
	if !containsProgressEvent(progress, CreateProgressEvent{
		Kind:    CreateProgressDetail,
		Stage:   CreateProgressStageValidateSSH,
		Message: "ssh validation attempt 1/2 failed: ssh validate 192.168.64.8:22: ssh: unable to authenticate, attempted methods [none], no supported methods remain; retrying",
	}) {
		t.Fatalf("progress = %#v, want retry detail", progress)
	}
}

func TestManagerDestroyPreservesRecordWhenMultipassDeleteFails(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindMultipass,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
		Multipass:   &MultipassDetails{InstanceName: "vm-alpha"},
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	manager := &Manager{
		Store:     store,
		Multipass: &fakeMultipass{deleteErr: errors.New("delete failed")},
		Now:       func() time.Time { return now },
	}

	err := manager.Destroy(context.Background(), "vm-alpha")
	if err == nil {
		t.Fatal("Destroy() error = nil, want delete failure")
	}

	if _, err := store.Get("vm-alpha"); err != nil {
		t.Fatalf("store.Get() error = %v, want record to remain", err)
	}
}

func TestManagerCreateReportsCleanupDeleteFailure(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		info:      MultipassInfo{IPv4: "192.168.64.8"},
		deleteErr: errors.New("delete failed"),
	}
	validator := &fakeValidator{err: errors.New("ssh failed")}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}

	_, err := manager.Create(context.Background(), CreateOptions{})
	if err == nil {
		t.Fatal("Create() error = nil, want validation failure with cleanup error")
	}
	if !strings.Contains(err.Error(), `cleanup multipass vm "noca-vm-base"`) {
		t.Fatalf("Create() error = %v, want cleanup failure context", err)
	}
	if !strings.Contains(err.Error(), "delete failed") {
		t.Fatalf("Create() error = %v, want underlying delete failure", err)
	}
}

func TestManagerCreateRollsBackWithDetachedContextWhenCallerCanceled(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{
		info: MultipassInfo{IPv4: "192.168.64.8"},
	}
	var cancelCaller context.CancelFunc
	validator := &fakeValidator{
		hook: func(ctx context.Context) {
			if cancelCaller != nil {
				cancelCaller()
			}
		},
		err: errors.New("ssh failed"),
	}
	manager := &Manager{
		Store:             store,
		Multipass:         mp,
		Validator:         validator,
		Now:               func() time.Time { return time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC) },
		IDGenerator:       func() string { return "vm-alpha" },
		PasswordGenerator: func() string { return "secret123!" },
		VNCPassword:       "noca-vnc",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelCaller = cancel

	_, err := manager.Create(ctx, CreateOptions{})
	if err == nil {
		t.Fatal("Create() error = nil, want validation failure")
	}
	if got := mp.deleteNames; len(got) != 1 || got[0] != defaultMultipassBaseName {
		t.Fatalf("deleteNames = %#v, want [%s]", got, defaultMultipassBaseName)
	}
	if mp.deleteCtxErrAtCall != nil {
		t.Fatalf("cleanup context was canceled at call time: %v", mp.deleteCtxErrAtCall)
	}
	if !mp.deleteCtxHasDeadline {
		t.Fatal("cleanup context did not carry a deadline")
	}
}

func TestManagerAddRejectsDuplicateDisplayName(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{ID: "vm-alpha", Kind: KindBYOVM, DisplayName: "shared", Port: 22, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	manager := &Manager{
		Store:              store,
		Validator:          &fakeValidator{},
		DesktopProvisioner: &fakeDesktopProvisioner{},
		Now:                func() time.Time { return now },
	}

	_, err := manager.Add(context.Background(), AddOptions{
		Kind:        KindBYOVM,
		DisplayName: "shared",
		Address:     "10.0.0.10",
		Port:        22,
		Username:    "ubuntu",
		Password:    "secret",
		OS:          "ubuntu-24.04",
	})
	if err == nil {
		t.Fatal("Add() error = nil, want duplicate-name error")
	}
}

func TestManagerAddBYOVMUsesProvidedAddressWithoutMultipass(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	validator := &fakeValidator{}
	detector := &fakePlatformDetector{platform: "linux-x86_64"}
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "linux-x86_64",
			Version:   "0.0.60",
			FileName:  "noca-controllers-linux-x86_64-v0.0.60.tar.gz",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.60.tar.gz"),
		},
	}
	installer := &fakeServiceInstaller{}
	manager := &Manager{
		Store:            store,
		Validator:        validator,
		PlatformDetector: detector,
		ServicePackages:  packages,
		ServiceInstaller: installer,
		Now:              func() time.Time { return now },
	}

	_, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "byovm-one",
		Address:             "10.0.0.10",
		Port:                2222,
		Username:            "ubuntu",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}

	record, err := store.Get("byovm-one")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if record.Address != "10.0.0.10" {
		t.Fatalf("record.Address = %q, want %q", record.Address, "10.0.0.10")
	}
	if validator.lastTarget != "10.0.0.10:2222" {
		t.Fatalf("validator.lastTarget = %q, want %q", validator.lastTarget, "10.0.0.10:2222")
	}
	if record.Multipass != nil {
		t.Fatalf("record.Multipass = %#v, want nil", record.Multipass)
	}
	if record.ServicePlatform != "linux-x86_64" {
		t.Fatalf("record.ServicePlatform = %q, want linux-x86_64", record.ServicePlatform)
	}
	if installer.calls != 1 {
		t.Fatalf("installer.calls = %d, want 1", installer.calls)
	}
	if detector.calls != 1 {
		t.Fatalf("detector.calls = %d, want 1", detector.calls)
	}
}

func TestManagerAddBYOVMEnablesTLSForCapableServicePackage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	installer := &fakeServiceInstaller{}
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: &fakePlatformDetector{platform: "linux-x86_64"},
		ServicePackages: &fakeServicePackages{ref: ServicePackageRef{
			Platform: "linux-x86_64", Version: "0.0.70", FileName: "services.tar.gz", LocalPath: "/tmp/services.tar.gz",
		}},
		ServiceInstaller: installer,
		Now:              func() time.Time { return time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC) },
	}
	record, err := manager.Add(context.Background(), AddOptions{
		Kind: KindBYOVM, DisplayName: "vm-tls", Address: "10.0.0.20", Port: 22, Username: "ubuntu", Password: "secret",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if record.ServiceTransport != ServiceTransportHTTPS {
		t.Fatalf("ServiceTransport = %q, want %q", record.ServiceTransport, ServiceTransportHTTPS)
	}
	if installer.lastServiceTLS == nil {
		t.Fatal("Install() did not receive service TLS material")
	}
	if _, err := os.Stat(ServiceTLSCAPath(record.ID)); err != nil {
		t.Fatalf("Stat(local CA) error = %v", err)
	}
}

func TestManagerAddBYOVMAllowsLatestServiceVersionWhenConfigMissing(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	validator := &fakeValidator{}
	detector := &fakePlatformDetector{platform: "linux-x86_64"}
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "linux-x86_64",
			Version:   "0.0.61",
			FileName:  "noca-controllers-linux-x86_64-v0.0.61.tar.gz",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.61.tar.gz"),
		},
	}
	installer := &fakeServiceInstaller{}
	manager := &Manager{
		Store:            store,
		Validator:        validator,
		PlatformDetector: detector,
		ServicePackages:  packages,
		ServiceInstaller: installer,
		Now:              func() time.Time { return time.Date(2026, 4, 30, 18, 0, 0, 0, time.UTC) },
	}

	record, err := manager.Add(context.Background(), AddOptions{
		Kind:        KindBYOVM,
		DisplayName: "byovm-one",
		Address:     "10.0.0.10",
		Port:        22,
		Username:    "ubuntu",
		Password:    "secret",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if record.NOCAServicesVersion != "0.0.61" {
		t.Fatalf("NOCAServicesVersion = %q, want 0.0.61", record.NOCAServicesVersion)
	}
	if len(validator.calls) != 1 {
		t.Fatalf("validator.calls = %#v, want one SSH validation", validator.calls)
	}
	if detector.calls != 1 {
		t.Fatalf("detector.calls = %d, want 1", detector.calls)
	}
	if packages.calls != 1 {
		t.Fatalf("packages.calls = %d, want 1", packages.calls)
	}
	if installer.calls != 1 {
		t.Fatalf("installer.calls = %d, want 1", installer.calls)
	}
}

func TestManagerAddBYOVMPersistsServiceMetadata(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 14, 10, 0, 0, 0, time.UTC)
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: &fakePlatformDetector{platform: "windows"},
		ServicePackages: &fakeServicePackages{
			ref: ServicePackageRef{
				Platform:  "windows",
				Version:   "0.0.60",
				FileName:  "noca-controllers-windows-v0.0.60.zip",
				LocalPath: filepath.Join(t.TempDir(), "noca-controllers-windows-v0.0.60.zip"),
			},
		},
		ServiceInstaller: &fakeServiceInstaller{},
		Now:              func() time.Time { return now },
	}

	record, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "byovm-one",
		Address:             "10.0.0.10",
		Port:                22,
		Username:            "Administrator",
		Password:            "ssh-secret",
		NOCAServicesVersion: "0.0.60",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if record.DesktopType != "" || record.DesktopHost != "" || record.DesktopPort != 0 || record.DesktopPassword != "" {
		t.Fatalf("record desktop metadata = %#v, want empty desktop fields for BYOVM service deployment", record)
	}
	if record.ServicePlatform != "windows" {
		t.Fatalf("record.ServicePlatform = %q, want windows", record.ServicePlatform)
	}
	if record.NOCAServicesVersion != "0.0.60" {
		t.Fatalf("record.NOCAServicesVersion = %q, want 0.0.60", record.NOCAServicesVersion)
	}
	if record.WindowsPythonPath != "" {
		t.Fatalf("record.WindowsPythonPath = %q, want empty auto-managed path", record.WindowsPythonPath)
	}

	persisted, err := store.Get("byovm-one")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if persisted.ServicePlatform != "windows" || persisted.WindowsPythonPath != "" {
		t.Fatalf("persisted record = %#v, want service metadata persisted", persisted)
	}
}

func TestManagerAddBYOVMDoesNotRequireWindowsPythonPromptBeforeInstall(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	validator := &fakeValidator{}
	detector := &fakePlatformDetector{platform: "windows"}
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "windows",
			Version:   "0.0.60",
			FileName:  "noca-controllers-windows-v0.0.60.zip",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-windows-v0.0.60.zip"),
		},
	}
	installer := &fakeServiceInstaller{}
	manager := &Manager{
		Store:            store,
		Validator:        validator,
		PlatformDetector: detector,
		ServicePackages:  packages,
		ServiceInstaller: installer,
		Now:              func() time.Time { return time.Date(2026, 4, 30, 18, 30, 0, 0, time.UTC) },
	}

	record, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "win-host",
		Address:             "10.0.0.40",
		Port:                22,
		Username:            "Administrator",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if len(validator.calls) != 1 {
		t.Fatalf("validator.calls = %#v, want one SSH validation", validator.calls)
	}
	if detector.calls != 1 {
		t.Fatalf("detector.calls = %d, want 1", detector.calls)
	}
	if packages.calls != 1 {
		t.Fatalf("packages.calls = %d, want 1", packages.calls)
	}
	if installer.calls != 1 {
		t.Fatalf("installer.calls = %d, want 1", installer.calls)
	}
	if installer.lastWindowsPythonPath != "" {
		t.Fatalf("installer.lastWindowsPythonPath = %q, want empty auto-managed path", installer.lastWindowsPythonPath)
	}
	if record.WindowsPythonPath != "" {
		t.Fatalf("WindowsPythonPath = %q, want empty auto-managed path", record.WindowsPythonPath)
	}
	if _, err := store.Get("win-host"); err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
}

func TestManagerAddBYOVMDeploysServicesAndPersistsRecord(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 30, 15, 0, 0, 0, time.UTC)
	detector := &fakePlatformDetector{platform: "windows"}
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "windows",
			Version:   "0.0.60",
			FileName:  "noca-controllers-windows-v0.0.60.zip",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-windows-v0.0.60.zip"),
		},
	}
	installer := &fakeServiceInstaller{}
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: detector,
		ServicePackages:  packages,
		ServiceInstaller: installer,
		DesktopProvisioner: &fakeDesktopProvisioner{
			err: errors.New("desktop provision should not run for byovm"),
		},
		Now: func() time.Time { return now },
	}

	record, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "win-host",
		Address:             "10.0.0.40",
		Port:                22,
		Username:            "Administrator",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if record.ServicePlatform != "windows" {
		t.Fatalf("ServicePlatform = %q, want windows", record.ServicePlatform)
	}
	if record.WindowsPythonPath != "" {
		t.Fatalf("WindowsPythonPath = %q, want empty auto-managed path", record.WindowsPythonPath)
	}
	if record.NOCAServicesVersion != "0.0.60" {
		t.Fatalf("NOCAServicesVersion = %q, want 0.0.60", record.NOCAServicesVersion)
	}
	if record.OS != "windows" {
		t.Fatalf("OS = %q, want windows", record.OS)
	}
	if detector.lastConnection.Host != "10.0.0.40" || detector.lastConnection.Port != 22 || detector.lastConnection.Username != "Administrator" || detector.lastConnection.Password != "secret" {
		t.Fatalf("detector.lastConnection = %#v, want BYOVM SSH connection info", detector.lastConnection)
	}
	if packages.lastPlatform != "windows" {
		t.Fatalf("packages.lastPlatform = %q, want windows", packages.lastPlatform)
	}
	if installer.lastConnection.Host != "10.0.0.40" || installer.lastConnection.Port != 22 || installer.lastConnection.Username != "Administrator" || installer.lastConnection.Password != "secret" {
		t.Fatalf("installer.lastConnection = %#v, want BYOVM SSH connection info", installer.lastConnection)
	}
	if installer.lastPackage != packages.ref {
		t.Fatalf("installer.lastPackage = %#v, want %#v", installer.lastPackage, packages.ref)
	}
	if installer.lastWindowsPythonPath != "" {
		t.Fatalf("installer.lastWindowsPythonPath = %q, want empty auto-managed path", installer.lastWindowsPythonPath)
	}
	if installer.calls != 1 {
		t.Fatalf("installer.calls = %d, want 1", installer.calls)
	}
	if _, err := store.Get("win-host"); err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
}

func TestManagerAddBYOVMRefreshesServiceAuthWhenPortsAlreadyActive(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "linux-x86_64",
			Version:   "0.0.60",
			FileName:  "noca-controllers-linux-x86_64-v0.0.60.tar.gz",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.60.tar.gz"),
		},
	}
	installer := &fakeServiceInstaller{}
	statusChecker := &fakeServiceStatusChecker{active: true}
	manager := &Manager{
		Store:                store,
		Validator:            &fakeValidator{},
		PlatformDetector:     &fakePlatformDetector{platform: "linux-x86_64"},
		ServicePackages:      packages,
		ServiceInstaller:     installer,
		ServiceStatusChecker: statusChecker,
		Now:                  func() time.Time { return time.Date(2026, 5, 15, 9, 0, 0, 0, time.UTC) },
	}

	var progress []string
	record, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "linux-host",
		Address:             "10.0.0.50",
		Port:                22,
		Username:            "ubuntu",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
		Progress: func(message string) {
			progress = append(progress, message)
		},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	assertActiveServicesAuthRefresh(t, store, packages, installer, statusChecker, record, progress)
}

func assertActiveServicesAuthRefresh(t *testing.T, store *Store, packages *fakeServicePackages, installer *fakeServiceInstaller, statusChecker *fakeServiceStatusChecker, record Record, progress []string) {
	t.Helper()
	if packages.calls != 0 {
		t.Fatalf("packages.calls = %d, want 0", packages.calls)
	}
	if installer.calls != 0 {
		t.Fatalf("installer.calls = %d, want 0", installer.calls)
	}
	if installer.refreshCalls != 1 {
		t.Fatalf("installer.refreshCalls = %d, want 1", installer.refreshCalls)
	}
	if installer.lastServiceAuthToken == "" || installer.lastAuthRefreshToken != installer.lastServiceAuthToken {
		t.Fatalf("installer auth tokens install=%q refresh=%q, want matching refresh token", installer.lastServiceAuthToken, installer.lastAuthRefreshToken)
	}
	if installer.lastAuthRefreshPlatform != "linux-x86_64" {
		t.Fatalf("installer.lastAuthRefreshPlatform = %q, want linux-x86_64", installer.lastAuthRefreshPlatform)
	}
	if statusChecker.calls != 1 {
		t.Fatalf("statusChecker.calls = %d, want 1", statusChecker.calls)
	}
	if statusChecker.lastConnection.Host != "10.0.0.50" || statusChecker.lastConnection.Port != 22 || statusChecker.lastConnection.Username != "ubuntu" || statusChecker.lastConnection.Password != "secret" {
		t.Fatalf("statusChecker.lastConnection = %#v, want BYOVM SSH connection info", statusChecker.lastConnection)
	}
	if statusChecker.lastPlatform != "linux-x86_64" {
		t.Fatalf("statusChecker.lastPlatform = %q, want linux-x86_64", statusChecker.lastPlatform)
	}
	if record.NOCAServicesVersion != "" {
		t.Fatalf("NOCAServicesVersion = %q, want empty because existing service version is unknown", record.NOCAServicesVersion)
	}
	if record.ServiceAuthToken == "" {
		t.Fatal("record.ServiceAuthToken is empty")
	}
	if record.ServicePlatform != "linux-x86_64" || record.OS != "linux-x86_64" || record.Status != StatusReady {
		t.Fatalf("record = %#v, want ready linux BYOVM", record)
	}
	if _, err := store.Get("linux-host"); err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	assertActiveServicesProgress(t, progress)
}

func assertActiveServicesProgress(t *testing.T, progress []string) {
	t.Helper()
	for _, want := range []string{
		"[3/5] Checking NOCA services status on 10.0.0.50:22",
		"[OK] NOCA services are already running; refreshing service auth token",
		"[5/5] Registering VM linux-host",
		"[OK] VM linux-host registered",
	} {
		if !containsString(progress, want) {
			t.Fatalf("progress = %#v, want %q", progress, want)
		}
	}
}

func TestManagerAddBYOVMDeploysServicesWhenPortsAreInactive(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "linux-x86_64",
			Version:   "0.0.60",
			FileName:  "noca-controllers-linux-x86_64-v0.0.60.tar.gz",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.60.tar.gz"),
		},
	}
	installer := &fakeServiceInstaller{}
	statusChecker := &fakeServiceStatusChecker{active: false}
	manager := &Manager{
		Store:                store,
		Validator:            &fakeValidator{},
		PlatformDetector:     &fakePlatformDetector{platform: "linux-x86_64"},
		ServicePackages:      packages,
		ServiceInstaller:     installer,
		ServiceStatusChecker: statusChecker,
		Now:                  func() time.Time { return time.Date(2026, 5, 15, 9, 30, 0, 0, time.UTC) },
	}

	var progress []string
	record, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "linux-host",
		Address:             "10.0.0.50",
		Port:                22,
		Username:            "ubuntu",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
		Progress: func(message string) {
			progress = append(progress, message)
		},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if packages.calls != 1 {
		t.Fatalf("packages.calls = %d, want 1", packages.calls)
	}
	if installer.calls != 1 {
		t.Fatalf("installer.calls = %d, want 1", installer.calls)
	}
	if record.NOCAServicesVersion != "0.0.60" {
		t.Fatalf("NOCAServicesVersion = %q, want 0.0.60", record.NOCAServicesVersion)
	}
	if record.ServiceAuthToken == "" {
		t.Fatal("record.ServiceAuthToken is empty")
	}
	if installer.lastServiceAuthToken != record.ServiceAuthToken {
		t.Fatalf("installer.lastServiceAuthToken = %q, want persisted token %q", installer.lastServiceAuthToken, record.ServiceAuthToken)
	}
	if record.ServiceTransport != ServiceTransportHTTPS || installer.lastServiceTLS == nil {
		t.Fatalf("service transport/TLS = %q/%v, want https/material", record.ServiceTransport, installer.lastServiceTLS)
	}
	persisted, err := store.Get("linux-host")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if persisted.ServiceAuthToken != record.ServiceAuthToken {
		t.Fatalf("persisted.ServiceAuthToken = %q, want %q", persisted.ServiceAuthToken, record.ServiceAuthToken)
	}
	for _, want := range []string{
		"[3/5] Checking NOCA services status on 10.0.0.50:22",
		"[OK] NOCA services are not currently running; deployment required",
		"[4/5] Deploying NOCA services package (platform=linux-x86_64, version=0.0.60)",
		"  - Resolving NOCA services package",
		"  - Installing NOCA services package on 10.0.0.50:22",
		"[OK] NOCA services package deployed",
	} {
		if !containsString(progress, want) {
			t.Fatalf("progress = %#v, want %q", progress, want)
		}
	}
	if containsString(progress, "[3/5] Resolving NOCA services package") {
		t.Fatalf("progress = %#v, want no duplicate [3/5] resolve step after status check", progress)
	}
}

func TestManagerAddBYOVMFailsWhenServiceStatusCheckFails(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	statusChecker := &fakeServiceStatusChecker{err: errors.New("status check failed")}
	manager := &Manager{
		Store:                store,
		Validator:            &fakeValidator{},
		PlatformDetector:     &fakePlatformDetector{platform: "linux-x86_64"},
		ServicePackages:      &fakeServicePackages{},
		ServiceInstaller:     &fakeServiceInstaller{},
		ServiceStatusChecker: statusChecker,
		Now:                  func() time.Time { return time.Date(2026, 5, 15, 9, 0, 0, 0, time.UTC) },
	}

	_, err := manager.Add(context.Background(), AddOptions{
		Kind:        KindBYOVM,
		DisplayName: "linux-host",
		Address:     "10.0.0.50",
		Port:        22,
		Username:    "ubuntu",
		Password:    "secret",
	})
	if err == nil || !strings.Contains(err.Error(), "check NOCA services status") || !strings.Contains(err.Error(), "status check failed") {
		t.Fatalf("Add() error = %v, want service status check failure", err)
	}
	if _, err := store.Get("linux-host"); err == nil {
		t.Fatal("store.Get() error = nil, want no persisted record on service status check failure")
	}
}

func TestManagerAddBYOVMReportsVerboseProgress(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	detector := &fakePlatformDetector{platform: "linux-x86_64"}
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "linux-x86_64",
			Version:   "0.0.60",
			FileName:  "noca-controllers-linux-x86_64-v0.0.60.tar.gz",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.60.tar.gz"),
		},
	}
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: detector,
		ServicePackages:  packages,
		ServiceInstaller: &fakeServiceInstaller{},
		Now:              func() time.Time { return time.Date(2026, 4, 30, 19, 0, 0, 0, time.UTC) },
	}

	var progress []string
	_, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "linux-host",
		Address:             "10.0.0.50",
		Port:                22,
		Username:            "ubuntu",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
		Progress: func(message string) {
			progress = append(progress, message)
		},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if packages.lastVersion != "0.0.60" {
		t.Fatalf("packages.lastVersion = %q, want 0.0.60", packages.lastVersion)
	}
	for _, want := range []string{
		"[1/5] Validating SSH connectivity to 10.0.0.50:22",
		"[OK] SSH connectivity validated",
		"[2/5] Detecting target platform over SSH",
		"[OK] Target platform detected: linux-x86_64",
		"[3/5] Resolving NOCA services package (platform=linux-x86_64, version=0.0.60)",
		"[OK] NOCA services package resolved: noca-controllers-linux-x86_64-v0.0.60.tar.gz",
		"[4/5] Installing NOCA services package on 10.0.0.50:22",
		"[OK] NOCA services package installed",
		"[5/5] Registering VM linux-host",
		"[OK] VM linux-host registered",
	} {
		if !containsString(progress, want) {
			t.Fatalf("progress = %#v, want %q", progress, want)
		}
	}
}

func TestManagerAddBYOVMPassesRequestedServiceVersionToPackages(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  "linux-x86_64",
			Version:   "0.0.77",
			FileName:  "noca-controllers-linux-x86_64-v0.0.77.tar.gz",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.77.tar.gz"),
		},
	}
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: &fakePlatformDetector{platform: "linux-x86_64"},
		ServicePackages:  packages,
		ServiceInstaller: &fakeServiceInstaller{},
		Now:              func() time.Time { return time.Date(2026, 4, 30, 19, 10, 0, 0, time.UTC) },
	}

	_, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "linux-host",
		Address:             "10.0.0.50",
		Port:                22,
		Username:            "ubuntu",
		Password:            "secret",
		NOCAServicesVersion: "0.0.77",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if packages.lastVersion != "0.0.77" {
		t.Fatalf("packages.lastVersion = %q, want 0.0.77", packages.lastVersion)
	}
}

func TestManagerAddBYOVMReportsPackageAndInstallerProgress(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	packagePath := filepath.Join(t.TempDir(), "noca-controllers-windows-v0.0.60.zip")
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: &fakePlatformDetector{platform: "windows"},
		ServicePackages: &fakeServicePackages{
			ref: ServicePackageRef{
				Platform:  "windows",
				Version:   "0.0.60",
				FileName:  "noca-controllers-windows-v0.0.60.zip",
				LocalPath: packagePath,
			},
			progressMessages: []string{
				"Using service package cache: /tmp/cache",
				"Downloading NOCA services package: noca-controllers-windows-v0.0.60.zip",
			},
		},
		ServiceInstaller: &fakeServiceInstaller{
			progressMessages: []string{
				"Starting NOCA services",
			},
		},
		Now: func() time.Time { return time.Date(2026, 4, 30, 19, 15, 0, 0, time.UTC) },
	}

	var progress []string
	_, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "win-host",
		Address:             "10.0.0.40",
		Port:                22,
		Username:            "Administrator",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
		Progress: func(message string) {
			progress = append(progress, message)
		},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	for _, want := range []string{
		"  - Using service package cache: /tmp/cache",
		"  - Downloading NOCA services package: noca-controllers-windows-v0.0.60.zip",
		"  - Starting NOCA services",
	} {
		if !containsString(progress, want) {
			t.Fatalf("progress = %#v, want %q", progress, want)
		}
	}
}

func TestManagerAddBYOVMReportsVerboseDetailProgress(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	packagePath := filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.60.tar.gz")
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: &fakePlatformDetector{platform: "linux-x86_64"},
		ServicePackages: &fakeServicePackages{
			ref: ServicePackageRef{
				Platform:  "linux-x86_64",
				Version:   "0.0.60",
				FileName:  "noca-controllers-linux-x86_64-v0.0.60.tar.gz",
				LocalPath: packagePath,
			},
		},
		ServiceInstaller: &fakeServiceInstaller{},
		Now:              func() time.Time { return time.Date(2026, 4, 30, 19, 30, 0, 0, time.UTC) },
	}

	var progress []string
	_, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "linux-host",
		Address:             "10.0.0.50",
		Port:                22,
		Username:            "ubuntu",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
		Verbose:             true,
		Progress: func(message string) {
			progress = append(progress, message)
		},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	for _, want := range []string{
		"  [detail] Requested NOCA services version: 0.0.60",
		"  [detail] Resolved NOCA services version: 0.0.60",
		"  [detail] NOCA services package cache path: " + packagePath,
		"  [detail] Installing package noca-controllers-linux-x86_64-v0.0.60.tar.gz from " + packagePath,
	} {
		if !containsString(progress, want) {
			t.Fatalf("progress = %#v, want %q", progress, want)
		}
	}
}

func TestManagerAddBYOVMDoesNotPersistWhenServiceInstallFails(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 30, 16, 0, 0, 0, time.UTC)
	manager := &Manager{
		Store:            store,
		Validator:        &fakeValidator{},
		PlatformDetector: &fakePlatformDetector{platform: "linux-x86_64"},
		ServicePackages: &fakeServicePackages{
			ref: ServicePackageRef{
				Platform:  "linux-x86_64",
				Version:   "0.0.60",
				FileName:  "noca-controllers-linux-x86_64-v0.0.60.tar.gz",
				LocalPath: filepath.Join(t.TempDir(), "noca-controllers-linux-x86_64-v0.0.60.tar.gz"),
			},
		},
		ServiceInstaller: &fakeServiceInstaller{err: errors.New("install failed")},
		Now:              func() time.Time { return now },
	}

	_, err := manager.Add(context.Background(), AddOptions{
		Kind:                KindBYOVM,
		DisplayName:         "linux-host",
		Address:             "10.0.0.50",
		Port:                22,
		Username:            "ubuntu",
		Password:            "secret",
		NOCAServicesVersion: "0.0.60",
	})
	if err == nil || !strings.Contains(err.Error(), "install failed") {
		t.Fatalf("Add() error = %v, want install failure", err)
	}
	if _, err := store.Get("linux-host"); err == nil {
		t.Fatal("store.Get() error = nil, want no persisted record on install failure")
	}
}
func TestManagerAddMultipassUsesInstanceInfoAddress(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.55"}}
	validator := &fakeValidator{}
	provisioner := &fakeDesktopProvisioner{
		result: DesktopProvisionResult{
			OS:              "ubuntu-24.04",
			DesktopType:     "vnc",
			DesktopHost:     "192.168.64.55",
			DesktopPort:     defaultVNCPort,
			DesktopPassword: "vnc-secret",
			DesktopWebURL:   "http://192.168.64.55:6080/vnc.html?autoconnect=true&resize=scale",
		},
	}
	manager := &Manager{
		Store:              store,
		Multipass:          mp,
		Validator:          validator,
		DesktopProvisioner: provisioner,
		Now:                func() time.Time { return now },
	}

	_, err := manager.Add(context.Background(), AddOptions{
		Kind:         KindMultipass,
		DisplayName:  "existing-vm",
		Port:         22,
		Username:     "ubuntu",
		Password:     "secret",
		OS:           "ubuntu-24.04",
		InstanceName: "existing-vm",
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}

	record, err := store.Get("existing-vm")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if record.Address != "192.168.64.55" {
		t.Fatalf("record.Address = %q, want %q", record.Address, "192.168.64.55")
	}
	if validator.lastTarget != "192.168.64.55:22" {
		t.Fatalf("validator.lastTarget = %q, want %q", validator.lastTarget, "192.168.64.55:22")
	}
	if record.Multipass == nil || record.Multipass.InstanceName != "existing-vm" {
		t.Fatalf("record.Multipass = %#v, want instance name existing-vm", record.Multipass)
	}
	if record.DesktopType != "vnc" || record.DesktopHost != "192.168.64.55" || record.DesktopPort != defaultVNCPort || record.DesktopPassword != "vnc-secret" {
		t.Fatalf("record desktop metadata = %#v, want provisioned VNC fields", record)
	}
	assertMultipassNoVNCURL(t, record.DesktopWebURL)
	if len(provisioner.calls) != 1 {
		t.Fatalf("len(provisioner.calls) = %d, want 1", len(provisioner.calls))
	}
	if got := provisioner.calls[0].Address; got != "192.168.64.55" {
		t.Fatalf("provisioner.calls[0].Address = %q, want %q", got, "192.168.64.55")
	}
}

func TestManagerAddMultipassDoesNotPersistServiceAuthToken(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	mp := &fakeMultipass{info: MultipassInfo{IPv4: "192.168.64.55"}}
	manager := &Manager{
		Store:              store,
		Multipass:          mp,
		Validator:          &fakeValidator{},
		DesktopProvisioner: &fakeDesktopProvisioner{},
		Now:                func() time.Time { return time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC) },
	}

	var progress []string
	record, err := manager.Add(context.Background(), AddOptions{
		Kind:         KindMultipass,
		DisplayName:  "existing-vm",
		Port:         22,
		Username:     "ubuntu",
		Password:     "secret",
		InstanceName: "existing-vm",
		Progress: func(message string) {
			progress = append(progress, message)
		},
	})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if !containsString(progress, "[note] vm add --kind=multipass only provisions desktop access; use --kind=byovm to deploy NOCA services") {
		t.Fatalf("progress = %#v, want multipass services note", progress)
	}
	if record.ServiceAuthToken != "" {
		t.Fatalf("ServiceAuthToken = %q, want empty for desktop-only add", record.ServiceAuthToken)
	}
	persisted, err := store.Get("existing-vm")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if persisted.ServiceAuthToken != "" {
		t.Fatalf("persisted ServiceAuthToken = %q, want empty for desktop-only add", persisted.ServiceAuthToken)
	}
}

func TestManagerDestroyDeletesMultipassThenRemovesRegistryRecord(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindMultipass,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
		Multipass:   &MultipassDetails{InstanceName: "vm-alpha"},
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	mp := &fakeMultipass{}
	manager := &Manager{Store: store, Multipass: mp, Now: func() time.Time { return now }}

	if err := manager.Destroy(context.Background(), "vm-alpha"); err != nil {
		t.Fatalf("Destroy() error = %v", err)
	}
	if got := mp.deleteNames; len(got) != 1 || got[0] != "vm-alpha" {
		t.Fatalf("deletedNames = %#v, want [vm-alpha]", got)
	}
	records, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("len(records) = %d, want 0", len(records))
	}
}

func TestManagerDestroyFallsBackToDisplayNameForLegacyMultipassRecord(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-legacy-id",
		Kind:        KindMultipass,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	mp := &fakeMultipass{}
	manager := &Manager{Store: store, Multipass: mp, Now: func() time.Time { return now }}

	if err := manager.Destroy(context.Background(), "vm-alpha"); err != nil {
		t.Fatalf("Destroy(display name) error = %v", err)
	}
	if got := mp.deleteNames; len(got) != 1 || got[0] != "vm-alpha" {
		t.Fatalf("deletedNames = %#v, want [vm-alpha]", got)
	}
	records, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("len(records) = %d, want 0", len(records))
	}
}

func TestManagerDestroyRemovesRegistryWhenMultipassInstanceMissing(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindMultipass,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
		Multipass:   &MultipassDetails{InstanceName: "vm-alpha"},
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	mp := &fakeMultipass{deleteErr: errors.New("instance vm-alpha does not exist")}
	manager := &Manager{Store: store, Multipass: mp, Now: func() time.Time { return now }}

	if err := manager.Destroy(context.Background(), "vm-alpha"); err != nil {
		t.Fatalf("Destroy() error = %v", err)
	}
	records, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("len(records) = %d, want 0", len(records))
	}
}

func TestManagerRemoveClearsLinkedSandboxesAndSkipsStaleEntries(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindBYOVM,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	linkStore := &fakeSandboxLinkStore{
		records: []SandboxLinkRecord{
			{ID: "sbx-1", LinkedVM: "vm-alpha", LinkedVMHost: "10.0.0.10"},
			{ID: "sbx-other", LinkedVM: "vm-beta", LinkedVMHost: "10.0.0.20"},
		},
	}
	var resetCalls []string
	manager := &Manager{
		Store:            store,
		SandboxLinkStore: linkStore,
		UnlinkSandbox: func(_ context.Context, sandboxID string) error {
			resetCalls = append(resetCalls, sandboxID)
			return linkStore.unlink(sandboxID)
		},
		Now: func() time.Time { return now },
	}

	if err := manager.Remove(context.Background(), "vm-alpha"); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if _, err := store.Get("vm-alpha"); err == nil {
		t.Fatal("store.Get() error = nil, want record removed")
	}
	if got := strings.Join(resetCalls, ","); got != "sbx-1" {
		t.Fatalf("resetCalls = %q, want sbx-1", got)
	}
	if linkStore.records[0].LinkedVM != "" || linkStore.records[0].LinkedVMHost != "" {
		t.Fatalf("sbx-1 record = %#v, want cleared link", linkStore.records[0])
	}
	if linkStore.records[1].LinkedVM != "vm-beta" {
		t.Fatalf("sbx-other record = %#v, want unchanged", linkStore.records[1])
	}
}

func TestManagerRemoveAbortsWhenSandboxResetFails(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	seed := Record{
		ID:          "vm-alpha",
		Kind:        KindBYOVM,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := store.Upsert(seed); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	linkStore := &fakeSandboxLinkStore{
		records: []SandboxLinkRecord{
			{ID: "sbx-1", LinkedVM: "vm-alpha", LinkedVMHost: "10.0.0.10"},
		},
	}
	manager := &Manager{
		Store:            store,
		SandboxLinkStore: linkStore,
		UnlinkSandbox: func(context.Context, string) error {
			return errors.New("rewrite failed")
		},
		Now: func() time.Time { return now },
	}

	if err := manager.Remove(context.Background(), "vm-alpha"); err == nil {
		t.Fatal("Remove() error = nil, want reset failure")
	}
	got, err := store.Get("vm-alpha")
	if err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if got.DisplayName != seed.DisplayName {
		t.Fatalf("DisplayName = %#v, want %#v", got.DisplayName, seed.DisplayName)
	}
	if linkStore.records[0].LinkedVM != "vm-alpha" {
		t.Fatalf("sandbox link record = %#v, want unchanged", linkStore.records[0])
	}
}

func TestManagerDestroyClearsLinkedSandboxesBeforeDeletingVM(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindMultipass,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
		Multipass:   &MultipassDetails{InstanceName: "vm-alpha"},
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	linkStore := &fakeSandboxLinkStore{
		records: []SandboxLinkRecord{
			{ID: "sbx-1", LinkedVM: "vm-alpha", LinkedVMHost: "10.0.0.10"},
		},
	}
	var resetCalls []string
	mp := &fakeMultipass{}
	manager := &Manager{
		Store:            store,
		Multipass:        mp,
		SandboxLinkStore: linkStore,
		UnlinkSandbox: func(_ context.Context, sandboxID string) error {
			resetCalls = append(resetCalls, sandboxID)
			return linkStore.unlink(sandboxID)
		},
		Now: func() time.Time { return now },
	}

	if err := manager.Destroy(context.Background(), "vm-alpha"); err != nil {
		t.Fatalf("Destroy() error = %v", err)
	}
	if got := strings.Join(resetCalls, ","); got != "sbx-1" {
		t.Fatalf("resetCalls = %q, want sbx-1", got)
	}
	if got := mp.deleteNames; len(got) != 1 || got[0] != "vm-alpha" {
		t.Fatalf("deleteNames = %#v, want [vm-alpha]", got)
	}
}

func TestManagerDestroyPersistsClearedLinksWhenMultipassDeleteFails(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindMultipass,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
		Multipass:   &MultipassDetails{InstanceName: "vm-alpha"},
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	linkStore := &fakeSandboxLinkStore{
		records: []SandboxLinkRecord{
			{ID: "sbx-1", LinkedVM: "vm-alpha", LinkedVMHost: "10.0.0.10"},
		},
	}
	manager := &Manager{
		Store:            store,
		Multipass:        &fakeMultipass{deleteErr: errors.New("delete failed")},
		SandboxLinkStore: linkStore,
		UnlinkSandbox: func(_ context.Context, sandboxID string) error {
			return linkStore.unlink(sandboxID)
		},
		Now: func() time.Time { return now },
	}

	if err := manager.Destroy(context.Background(), "vm-alpha"); err == nil {
		t.Fatal("Destroy() error = nil, want delete failure")
	}
	if _, err := store.Get("vm-alpha"); err != nil {
		t.Fatalf("store.Get() error = %v", err)
	}
	if linkStore.records[0].LinkedVM != "" || linkStore.records[0].LinkedVMHost != "" {
		t.Fatalf("sandbox link record = %#v, want cleared link", linkStore.records[0])
	}
}

func TestManagerRemoveReturnsNotFoundForMissingRecord(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindBYOVM,
		DisplayName: "vm-alpha",
		Port:        22,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	manager := &Manager{Store: store, Now: func() time.Time { return now }}

	err := manager.Remove(context.Background(), "vm-missing")
	if err == nil {
		t.Fatal("Remove() error = nil, want not found")
	}
	if !strings.Contains(err.Error(), `vm "vm-missing" was not found in the local registry`) {
		t.Fatalf("Remove() error = %q, want not found message", err)
	}

	if _, getErr := store.Get("vm-alpha"); getErr != nil {
		t.Fatalf("store.Get(vm-alpha) error = %v, want record preserved", getErr)
	}
}

func TestManagerListReturnsRegistryRecordsWithoutMultipassInspection(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	for _, record := range []Record{
		{
			ID:          "vm-missing",
			Kind:        KindMultipass,
			DisplayName: "vm-missing",
			Address:     "192.168.64.8",
			Port:        22,
			Username:    "ubuntu",
			Status:      StatusReady,
			CreatedAt:   now,
			UpdatedAt:   now,
			Multipass:   &MultipassDetails{InstanceName: "vm-missing"},
		},
		{
			ID:          "vm-live",
			Kind:        KindMultipass,
			DisplayName: "vm-live",
			Address:     "192.168.64.9",
			Port:        22,
			Username:    "ubuntu",
			Status:      StatusReady,
			CreatedAt:   now,
			UpdatedAt:   now,
			Multipass:   &MultipassDetails{InstanceName: "vm-live"},
		},
		{
			ID:          "byo-live",
			Kind:        KindBYOVM,
			DisplayName: "byo-live",
			Address:     "10.0.0.10",
			Port:        22,
			Username:    "ubuntu",
			Status:      StatusReady,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
	} {
		if err := store.Upsert(record); err != nil {
			t.Fatalf("seed Upsert() error = %v", err)
		}
	}

	manager := &Manager{
		Store: store,
		Multipass: &fakeMultipass{
			infoErrByName: map[string]error{
				"vm-live":    errors.New("inspect multipass vm \"vm-live\": ssh connection failed"),
				"vm-missing": errors.New("inspect multipass vm \"vm-missing\": instance does not exist"),
			},
		},
	}

	records, err := manager.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}

	if len(records) != 3 {
		t.Fatalf("len(records) = %d, want 3", len(records))
	}
	for _, want := range []string{"vm-live", "vm-missing", "byo-live"} {
		found := false
		for _, record := range records {
			if record.ID == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("records missing %q: %#v", want, records)
		}
	}

	if got := manager.Multipass.(*fakeMultipass).calls; len(got) != 0 {
		t.Fatalf("multipass calls = %#v, want no runtime inspection during list", got)
	}
}

func TestManagerListIgnoresMultipassConnectivityFailures(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Date(2026, 4, 13, 16, 0, 0, 0, time.UTC)
	if err := store.Upsert(Record{
		ID:          "vm-alpha",
		Kind:        KindMultipass,
		DisplayName: "vm-alpha",
		Address:     "192.168.64.8",
		Port:        22,
		Username:    "ubuntu",
		Status:      StatusReady,
		CreatedAt:   now,
		UpdatedAt:   now,
		Multipass:   &MultipassDetails{InstanceName: "vm-alpha"},
	}); err != nil {
		t.Fatalf("seed Upsert() error = %v", err)
	}

	manager := &Manager{
		Store: store,
		Multipass: &fakeMultipass{
			infoErrByName: map[string]error{
				"vm-alpha": errors.New("multipass daemon unavailable"),
			},
		},
	}

	records, err := manager.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(records) != 1 || records[0].ID != "vm-alpha" {
		t.Fatalf("records = %#v, want registry record returned unchanged", records)
	}

	if _, getErr := store.Get("vm-alpha"); getErr != nil {
		t.Fatalf("store.Get(vm-alpha) error = %v, want record preserved", getErr)
	}

	if got := manager.Multipass.(*fakeMultipass).calls; len(got) != 0 {
		t.Fatalf("multipass calls = %#v, want no runtime inspection during list", got)
	}
}

type fakeMultipass struct {
	info                   MultipassInfo
	infoByName             map[string]MultipassInfo
	state                  MultipassInstanceState
	stateErr               error
	checkErr               error
	launchErr              error
	cloneErr               error
	startErr               error
	stopErr                error
	infoErr                error
	infoErrByName          map[string]error
	waitErr                error
	execErr                error
	deleteErr              error
	launchOpts             LaunchOptions
	launchCloudInitPath    string
	launchCloudInitContent string
	deleteNames            []string
	deleteCalled           bool
	deleteCtxErrAtCall     error
	deleteCtxHasDeadline   bool
	cloneCalls             []cloneCall
	startNames             []string
	stopNames              []string
	calls                  []string
	execs                  []execCall
}

type cloneCall struct {
	Source string
	Name   string
}

type execCall struct {
	Name  string
	Args  []string
	Stdin string
}

func (f *fakeMultipass) Check(context.Context) error {
	f.calls = append(f.calls, "check")
	return f.checkErr
}

func (f *fakeMultipass) Launch(_ context.Context, opts LaunchOptions) error {
	f.calls = append(f.calls, "launch")
	f.launchOpts = opts
	data, err := os.ReadFile(opts.CloudInitPath)
	if err != nil {
		return err
	}
	f.launchCloudInitPath = opts.CloudInitPath
	f.launchCloudInitContent = string(data)
	return f.launchErr
}

func (f *fakeMultipass) InstanceState(context.Context, string) (MultipassInstanceState, error) {
	f.calls = append(f.calls, "state")
	if f.stateErr != nil {
		return "", f.stateErr
	}
	if f.state == "" {
		return "", errors.New("instance noca-vm-base does not exist")
	}
	return f.state, nil
}

func (f *fakeMultipass) Clone(_ context.Context, source, name string) error {
	f.calls = append(f.calls, "clone")
	f.cloneCalls = append(f.cloneCalls, cloneCall{Source: source, Name: name})
	return f.cloneErr
}

func (f *fakeMultipass) Start(_ context.Context, name string) error {
	f.calls = append(f.calls, "start")
	f.startNames = append(f.startNames, name)
	return f.startErr
}

func (f *fakeMultipass) Stop(_ context.Context, name string) error {
	f.calls = append(f.calls, "stop")
	f.stopNames = append(f.stopNames, name)
	return f.stopErr
}

func (f *fakeMultipass) WaitForCloudInit(context.Context, string) error {
	f.calls = append(f.calls, "wait")
	return f.waitErr
}

func (f *fakeMultipass) Exec(_ context.Context, name string, args ...string) error {
	f.calls = append(f.calls, "exec")
	f.execs = append(f.execs, execCall{Name: name, Args: append([]string(nil), args...)})
	return f.execErr
}

func (f *fakeMultipass) ExecWithStdin(ctx context.Context, name, input string, args ...string) error {
	err := f.Exec(ctx, name, args...)
	f.execs[len(f.execs)-1].Stdin = input
	return err
}

func (f *fakeMultipass) ExecProvisionScript(ctx context.Context, name, script string) (string, error) {
	return "", f.ExecWithStdin(ctx, name, script, "sudo", "-n", "bash", "-c", desktopPublicStdinCommand)
}

func (f *fakeMultipass) Info(_ context.Context, name string) (MultipassInfo, error) {
	f.calls = append(f.calls, "info")
	if err, ok := f.infoErrByName[name]; ok {
		return MultipassInfo{}, err
	}
	if info, ok := f.infoByName[name]; ok {
		return info, nil
	}
	return f.info, f.infoErr
}

func (f *fakeMultipass) Delete(ctx context.Context, name string) error {
	f.calls = append(f.calls, "delete")
	f.deleteCtxErrAtCall = ctx.Err()
	if _, ok := ctx.Deadline(); ok {
		f.deleteCtxHasDeadline = true
	}
	f.deleteNames = append(f.deleteNames, name)
	f.deleteCalled = true
	return f.deleteErr
}

type fakeValidator struct {
	err        error
	errs       []error
	hook       func(context.Context)
	lastTarget string
	calls      []string
}

func (f *fakeValidator) Validate(ctx context.Context, host string, port int, _ string, _ string) error {
	f.calls = append(f.calls, "validate")
	if f.hook != nil {
		f.hook(ctx)
	}
	f.lastTarget = fmt.Sprintf("%s:%d", host, port)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return err
	}
	return f.err
}

type fakeDesktopProvisioner struct {
	result DesktopProvisionResult
	err    error
	calls  []AddOptions
}

type fakePlatformDetector struct {
	platform       string
	err            error
	lastConnection SSHConnectionInfo
	calls          int
}

func (f *fakePlatformDetector) Detect(_ context.Context, conn SSHConnectionInfo) (string, error) {
	f.calls++
	f.lastConnection = conn
	if f.err != nil {
		return "", f.err
	}
	return f.platform, nil
}

type fakeServicePackages struct {
	ref              ServicePackageRef
	err              error
	lastPlatform     string
	lastVersion      string
	calls            int
	progressMessages []string
}

func (f *fakeServicePackages) Ensure(_ context.Context, platform, version string) (ServicePackageRef, error) {
	f.calls++
	f.lastPlatform = platform
	f.lastVersion = version
	if f.err != nil {
		return ServicePackageRef{}, f.err
	}
	return f.ref, nil
}

func (f *fakeServicePackages) EnsureWithProgress(ctx context.Context, platform, version string, progress ServicePackageProgressFunc) (ServicePackageRef, error) {
	if progress != nil {
		for _, message := range f.progressMessages {
			progress(message)
		}
	}
	return f.Ensure(ctx, platform, version)
}

type fakeServiceInstaller struct {
	err                     error
	refreshErr              error
	lastConnection          SSHConnectionInfo
	lastPackage             ServicePackageRef
	lastWindowsPythonPath   string
	lastServiceAuthToken    string
	lastServiceTLS          *ServiceTLSMaterial
	lastAuthRefreshPlatform string
	lastAuthRefreshToken    string
	calls                   int
	refreshCalls            int
	progressMessages        []string
}

func (f *fakeServiceInstaller) Install(_ context.Context, opts InstallOptions) error {
	f.calls++
	f.lastConnection = opts.Connection
	f.lastPackage = opts.Package
	f.lastWindowsPythonPath = opts.WindowsPythonPath
	f.lastServiceAuthToken = opts.ServiceAuthToken
	f.lastServiceTLS = opts.ServiceTLS
	if opts.Progress != nil {
		for _, message := range f.progressMessages {
			opts.Progress(message)
		}
	}
	if f.err != nil {
		return f.err
	}
	return nil
}

func (f *fakeServiceInstaller) RefreshServiceAuth(_ context.Context, opts ServiceAuthOptions) error {
	f.refreshCalls++
	f.lastConnection = opts.Connection
	f.lastAuthRefreshPlatform = opts.Platform
	f.lastAuthRefreshToken = opts.ServiceAuthToken
	f.lastServiceAuthToken = opts.ServiceAuthToken
	f.lastServiceTLS = opts.ServiceTLS
	if opts.Progress != nil {
		for _, message := range f.progressMessages {
			opts.Progress(message)
		}
	}
	if f.refreshErr != nil {
		return f.refreshErr
	}
	return nil
}

type fakeServiceStatusChecker struct {
	active         bool
	err            error
	calls          int
	lastConnection SSHConnectionInfo
	lastPlatform   string
}

func (f *fakeServiceStatusChecker) ServicesActive(_ context.Context, opts ServiceStatusOptions) (bool, error) {
	f.calls++
	f.lastConnection = opts.Connection
	f.lastPlatform = opts.Platform
	if f.err != nil {
		return false, f.err
	}
	return f.active, nil
}

type fakeSandboxLinkStore struct {
	records []SandboxLinkRecord
}

func (f *fakeSandboxLinkStore) LoadSandboxLinks() ([]SandboxLinkRecord, error) {
	return append([]SandboxLinkRecord(nil), f.records...), nil
}

func (f *fakeSandboxLinkStore) unlink(id string) error {
	for i := range f.records {
		if f.records[i].ID == id {
			f.records[i].LinkedVM = ""
			f.records[i].LinkedVMHost = ""
		}
	}
	return nil
}

func (f *fakeDesktopProvisioner) Provision(_ context.Context, opts AddOptions) (DesktopProvisionResult, error) {
	f.calls = append(f.calls, opts)
	if f.err != nil {
		return DesktopProvisionResult{}, f.err
	}
	if f.result == (DesktopProvisionResult{}) {
		return DesktopProvisionResult{
			OS:              strutil.FirstNonEmpty(opts.OS, defaultCreateDisplayOS),
			DesktopType:     "vnc",
			DesktopHost:     opts.Address,
			DesktopPort:     defaultVNCPort,
			DesktopPassword: "vnc-secret",
			DesktopWebURL:   desktopWebURL(opts.Address),
		}, nil
	}
	return f.result, nil
}

func configureCreateServiceDeployment(t *testing.T, manager *Manager, platform string) (*fakePlatformDetector, *fakeServicePackages, *fakeServiceInstaller, *fakeServiceStatusChecker) {
	t.Helper()

	detector := &fakePlatformDetector{platform: platform}
	packages := &fakeServicePackages{
		ref: ServicePackageRef{
			Platform:  platform,
			Version:   "0.0.60",
			FileName:  "noca-controllers-" + platform + "-v0.0.60.tar.gz",
			LocalPath: filepath.Join(t.TempDir(), "noca-controllers-"+platform+"-v0.0.60.tar.gz"),
		},
	}
	installer := &fakeServiceInstaller{}
	statusChecker := &fakeServiceStatusChecker{active: false}
	manager.PlatformDetector = detector
	manager.ServicePackages = packages
	manager.ServiceInstaller = installer
	manager.ServiceStatusChecker = statusChecker
	return detector, packages, installer, statusChecker
}

func sequenceTimeNow(t *testing.T, values ...time.Time) func() time.Time {
	t.Helper()
	index := 0
	return func() time.Time {
		if index >= len(values) {
			t.Fatalf("PerformanceNow called more than %d times", len(values))
			return time.Time{}
		}
		value := values[index]
		index++
		return value
	}
}

func containsProgressEvent(values []CreateProgressEvent, want CreateProgressEvent) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func containsOrderedProgressSubsequence(values, want []CreateProgressEvent) bool {
	if len(want) == 0 {
		return true
	}
	index := 0
	for _, value := range values {
		if value == want[index] {
			index++
			if index == len(want) {
				return true
			}
		}
	}
	return false
}

func containsProgressKind(values []CreateProgressEvent, want CreateProgressKind) bool {
	for _, value := range values {
		if value.Kind == want {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
