//go:build !windows
// +build !windows

// Copyright 2015 - 2017 Ka-Hing Cheung
// Copyright 2021 Yandex LLC
// Copyright 2024 Tigris Data, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/kardianos/osext"
	"github.com/tigrisdata/tigrisfs/core"
	"github.com/tigrisdata/tigrisfs/core/cfg"
)

var signalsToHandle = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGUSR1}

func isSigUsr1(s os.Signal) bool {
	return s == syscall.SIGUSR1
}

const canDaemonize = true

const daemonChildEnv = "TIGRISFS_DAEMON_CHILD"

type Daemonizer struct {
	ready *os.File
}

func NewDaemonizer() *Daemonizer {
	return &Daemonizer{}
}

func (p *Daemonizer) Daemonize(logFile string) error {
	if os.Getenv(daemonChildEnv) == "1" {
		// ExtraFiles starts at descriptor 3. Keep it out of later execs.
		syscall.CloseOnExec(3)
		p.ready = os.NewFile(3, "daemon readiness")
		return os.Unsetenv(daemonChildEnv)
	}

	messageArg0()
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { mainLog.E(reader.Close()) }()

	cmd := exec.Command(os.Args[0], os.Args[1:]...)
	cmd.Env = append(os.Environ(), daemonChildEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{writer}
	if logFile == "stderr" || logFile == "/dev/stderr" {
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	}
	err = cmd.Start()
	mainLog.E(writer.Close())
	if err != nil {
		return err
	}

	var status [1]byte
	_, err = io.ReadFull(reader, status[:])
	if err != nil {
		return fmt.Errorf("reading daemon startup status: %w", err)
	}
	if status[0] == 1 {
		os.Exit(0)
	}
	return fmt.Errorf("daemon startup failed")
}

// The inherited pipe remains writable after the child gives up root.
func (p *Daemonizer) NotifySuccess(success bool) {
	var status byte
	if success {
		status = 1
	}
	_, err := p.ready.Write([]byte{status})
	mainLog.E(err)
	mainLog.E(p.ready.Close())
}

// Mount the file system based on the supplied arguments, returning a
// MountedFS that can be joined to wait for unmounting.
func mount(
	ctx context.Context,
	bucketName string,
	flags *cfg.FlagStorage,
) (fs *core.Goofys, mfs core.MountedFS, err error) {
	if flags.ClusterMode {
		return core.MountCluster(ctx, bucketName, flags)
	} else {
		return core.MountFuse(ctx, bucketName, flags)
	}
}

func messagePath() {
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "PATH=") {
			return
		}
	}

	// mount -a seems to run goofys without PATH
	// usually fusermount is in /bin
	mainLog.E(os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"))
}

func messageArg0() {
	var err error
	os.Args[0], err = osext.Executable()
	if err != nil {
		panic(fmt.Sprintf("Unable to discover current executable: %v", err))
	}
}

func setuid(uid int) error {
	return changeProcessID(uid, os.Getuid(), os.Geteuid(), syscall.Setuid)
}

func setgid(gid int) error {
	return changeProcessID(gid, os.Getgid(), os.Getegid(), syscall.Setgid)
}

// Restricted processes may be denied even a no-op credential syscall.
func changeProcessID(target, realID, effectiveID int, set func(int) error) error {
	if target == realID && target == effectiveID && os.Geteuid() != 0 {
		return nil
	}
	return set(target)
}
