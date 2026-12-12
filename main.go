// Copyright 2015 - 2017 Ka-Hing Cheung
// Copyright 2015 - 2017 Google Inc. All Rights Reserved.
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
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/tigrisdata/tigrisfs/core"
	"github.com/tigrisdata/tigrisfs/core/cfg"
	"github.com/tigrisdata/tigrisfs/lib"
	"github.com/tigrisdata/tigrisfs/log"
	"github.com/urfave/cli"

	_ "net/http/pprof"
)

var mainLog = log.GetLogger("main")

// dropPrivileges changes to gid and then to uid; a zero id is left alone.
// The group has to go first: once the process is no longer root it is not
// allowed to change its group.
func dropPrivileges(uid, gid int, setuid, setgid func(int) error) error {
	if gid != 0 {
		if err := setgid(gid); err != nil {
			return fmt.Errorf("setgid(%d): %w", gid, err)
		}
	}
	if uid != 0 {
		if err := setuid(uid); err != nil {
			return fmt.Errorf("setuid(%d): %w", uid, err)
		}
	}
	return nil
}

// A mount is ready only after the daemon assumes the requested identity.
func finishMountStartup(drop func() error, unmount func() error) error {
	if err := drop(); err != nil {
		if cleanupErr := unmount(); cleanupErr != nil {
			return errors.Join(err, fmt.Errorf("unmount after privilege drop failed: %w", cleanupErr))
		}
		return err
	}
	return nil
}

// checkArgs reports whether --help was given, and otherwise whether the
// command line has the bucket and mount point it needs.
func checkArgs(c *cli.Context) (showHelp bool, err error) {
	if c.Bool("help") {
		return true, nil
	}
	// We should get two arguments exactly. Otherwise error out.
	if len(c.Args()) != 2 {
		return false, fmt.Errorf("%s takes exactly two arguments", c.App.Name)
	}
	return false, nil
}

func registerSIGINTHandler(fs *core.Goofys, mfs core.MountedFS, flags *cfg.FlagStorage) {
	// Register for SIGINT.
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, signalsToHandle...)

	// Start a goroutine that will unmount when the signal is received.
	go func() {
		for {
			s := <-signalChan
			if isSigUsr1(s) {
				mainLog.Info().Str("signal", fmt.Sprintf("%v", s)).Msg("Received signal")
				fs.SigUsr1()
				continue
			}

			mainLog.Info().Str("signal", fmt.Sprintf("%v", s)).Msg("Received signal, attempting to unmount...")

			err := mfs.Unmount()
			if err != nil {
				mainLog.Error().Str("signal", fmt.Sprintf("%v", s)).Err(err).Msg("Failed to unmount in response to signal")
			} else {
				mainLog.Info().Str("mountPoint", flags.MountPoint).Str("signal", fmt.Sprintf("%v", s)).Msg("Successfully unmounted in response to signal")
				return
			}
		}
	}()
}

func main() {
	messagePath()

	app := cfg.NewApp()

	var flags *cfg.FlagStorage
	var child *os.Process

	app.Action = func(c *cli.Context) (err error) {
		showHelp, err := checkArgs(c)
		if showHelp {
			mainLog.E(cli.ShowAppHelp(c))
			return nil
		}
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Error: %v.\n\n", err)
			mainLog.E(cli.ShowAppHelp(c))
			os.Exit(1)
		}

		// Populate and parse flags.
		bucketName := c.Args()[0]
		flags = cfg.PopulateFlags(c)
		if flags == nil {
			mainLog.E(cli.ShowAppHelp(c))
			err = fmt.Errorf("invalid arguments")
			return
		}
		defer func() {
			time.Sleep(time.Second)
			flags.Cleanup()
		}()

		var daemonizer *Daemonizer
		if !canDaemonize {
			flags.Foreground = true
		}

		if !flags.Foreground {
			daemonizer = NewDaemonizer()
			// Do not close stderr before mounting to print mount errors
			initLogFile := flags.LogFile
			if initLogFile == "" || initLogFile == "syslog" {
				initLogFile = "stderr"
			}
			if err = daemonizer.Daemonize(initLogFile); err != nil {
				return err
			}
		}

		err = cfg.InitLoggers(flags)
		if err != nil {
			if !flags.Foreground {
				daemonizer.NotifySuccess(false)
			}
			mainLog.Fatal().Err(err).Msg("Unable to initialize logger")
		}

		mainLog.Debug().Interface("flags", flags).Msg("config")

		mainLog.Info().Str("version", cfg.Version).Msg("Starting TigrisFS version")
		mainLog.Info().Str("bucketName", bucketName).Str("mountPoint", flags.MountPoint).Msg("Mounting")
		mainLog.Info().Uint32("uid", flags.Uid).Uint32("defaultGid", flags.Gid).Msg("Default uid=gid")

		// Mount the file system.
		fs, mfs, err := mount(
			context.Background(),
			bucketName,
			flags)

		pprof := flags.PProf
		if pprof == "" {
			pprof = os.Getenv("PPROF")
		}
		var profiler net.Listener
		if err == nil && pprof != "" {
			if !strings.Contains(pprof, ":") {
				pprof = "127.0.0.1:" + pprof
			}
			// Reserve a privileged port while still root. Serve only once ready.
			var listenErr error
			profiler, listenErr = net.Listen("tcp", pprof)
			mainLog.E(listenErr)
		}
		if err == nil {
			err = finishMountStartup(func() error {
				return dropPrivileges(flags.Setuid, flags.Setgid, setuid, setgid)
			}, mfs.Unmount)
		}
		if profiler != nil {
			if err != nil {
				mainLog.E(profiler.Close())
			} else {
				go func() { mainLog.E(http.Serve(profiler, nil)) }()
			}
		}

		if err != nil {
			if !flags.Foreground {
				daemonizer.NotifySuccess(false)
				// if demonized but started from terminal show error to the user
				if lib.IsTTY(os.Stderr) {
					_, _ = fmt.Fprintf(os.Stderr, "Mounting file system failed: %v\n", err)
				}
			}
			mainLog.Fatal().Err(err).Msg("Mounting file system failed")
			// fatal also terminates itself
		} else {
			mainLog.Info().Msg("File system has been successfully mounted.")
			if !flags.Foreground {
				// if demonized but started from terminal show success to the user
				if lib.IsTTY(os.Stderr) {
					_, _ = fmt.Fprintf(os.Stderr, "File system has been successfully mounted\n")
				}
				daemonizer.NotifySuccess(true)
				mainLog.Debug().Msg("Process is daemonized. Closing stdout and stderr.")
				mainLog.E(os.Stderr.Close())
				mainLog.E(os.Stdout.Close())
			}
			// Let the user unmount with Ctrl-C (SIGINT)
			registerSIGINTHandler(fs, mfs, flags)

			// Wait for the file system to be unmounted.
			err = mfs.Join(context.Background())
			if err != nil {
				err = fmt.Errorf("MountedFileSystem.Join: %v", err)
				return
			}
			fs.SyncTree(nil)

			mainLog.Info().Msg("Successfully exiting.")
		}
		return
	}

	err := app.Run(cfg.MessageMountFlags(os.Args))
	if err != nil {
		if flags != nil && !flags.Foreground && child != nil {
			mainLog.Fatal().Msg("Unable to mount file system, see syslog for details")
		}
		os.Exit(1)
	}
}
