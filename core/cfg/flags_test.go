package cfg

import (
	"io"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/urfave/cli"
)

// populateFlagsAs parses a command line the way main does, as if the process
// had the given user and group.
func populateFlagsAs(t *testing.T, uid, gid int, args ...string) *FlagStorage {
	t.Helper()
	oldUID, oldGID := processUID, processGID
	processUID = func() int { return uid }
	processGID = func() int { return gid }
	t.Cleanup(func() { processUID, processGID = oldUID, oldGID })

	var flags *FlagStorage
	app := NewApp()
	app.Writer = io.Discard
	app.ErrWriter = io.Discard
	app.Action = func(c *cli.Context) error {
		flags = PopulateFlags(c)
		return nil
	}
	args = append(append([]string{"tigrisfs"}, args...), "bucket", t.TempDir())
	if err := app.Run(args); err != nil {
		t.Fatalf("app.Run: %v", err)
	}
	if flags == nil {
		t.Fatal("PopulateFlags rejected the command line")
	}
	t.Cleanup(flags.Cleanup)
	return flags
}

// --uid and --gid set the owner of the files in the mount. For a root process
// they also stand in for --setuid and --setgid, so that the daemon gives up
// root. They must not do that for a process that cannot change its user or
// group: since a failed change stops the mount, an implied change that can
// never work would make the mount impossible to start.
func TestOwnerFlagsImplyPrivilegeDrop(t *testing.T) {
	// --setuid and --setgid default to the IDs of the process running the test
	defaultUID, defaultGID := MyUserAndGroup()

	cases := []struct {
		description            string
		processUID, processGID int
		args                   []string
		expectedSetuid         int
		expectedSetgid         int
	}{
		{
			description: "root: --uid and --gid imply both changes",
			processUID:  0, processGID: 0,
			args:           []string{"--uid", "1000", "--gid", "1001"},
			expectedSetuid: 1000, expectedSetgid: 1001,
		},
		{
			description: "root: --gid alone implies the group change only",
			processUID:  0, processGID: 0,
			args:           []string{"--gid", "1001"},
			expectedSetuid: defaultUID, expectedSetgid: 1001,
		},
		{
			// The case that broke: an arbitrary user in the root group, as
			// some container platforms run workloads.
			description: "not root, in the root group: --gid implies nothing",
			processUID:  1000, processGID: 0,
			args:           []string{"--gid", "1001"},
			expectedSetuid: defaultUID, expectedSetgid: defaultGID,
		},
		{
			description: "not root, in the root group: --uid and --gid imply nothing",
			processUID:  1000, processGID: 0,
			args:           []string{"--uid", "1000", "--gid", "1001"},
			expectedSetuid: defaultUID, expectedSetgid: defaultGID,
		},
		{
			description: "not root, not in the root group: nothing is implied",
			processUID:  1000, processGID: 1000,
			args:           []string{"--uid", "1000", "--gid", "1001"},
			expectedSetuid: defaultUID, expectedSetgid: defaultGID,
		},
		{
			// Unchanged: the group is only implied for the root group.
			description: "root outside the root group: only the user change is implied",
			processUID:  0, processGID: 20,
			args:           []string{"--uid", "1000", "--gid", "1001"},
			expectedSetuid: 1000, expectedSetgid: defaultGID,
		},
		{
			description: "root: explicit --setuid and --setgid win, and 0 opts out",
			processUID:  0, processGID: 0,
			args:           []string{"--uid", "1000", "--gid", "1001", "--setuid", "0", "--setgid", "0"},
			expectedSetuid: 0, expectedSetgid: 0,
		},
		{
			description: "root: --uid 0 and --gid 0 imply nothing",
			processUID:  0, processGID: 0,
			args:           []string{"--uid", "0", "--gid", "0"},
			expectedSetuid: defaultUID, expectedSetgid: defaultGID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			flags := populateFlagsAs(t, tc.processUID, tc.processGID, tc.args...)
			if flags.Setuid != tc.expectedSetuid || flags.Setgid != tc.expectedSetgid {
				t.Errorf("Setuid/Setgid = %d/%d, expected %d/%d",
					flags.Setuid, flags.Setgid, tc.expectedSetuid, tc.expectedSetgid)
			}
		})
	}
}

func TestS3No100Continue(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"default", nil, false},
		{"disabled", []string{"--no-100-continue"}, true},
		{"explicit false", []string{"--no-100-continue=false"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := populateFlagsAs(t, 1000, 1000, tc.args...)
			config := flags.Backend.(*S3Config)
			config.Session = &session.Session{}
			awsConfig, err := config.ToAwsConfig(flags)
			if err != nil {
				t.Fatal(err)
			}
			if got := aws.BoolValue(awsConfig.S3Disable100Continue); got != tc.want {
				t.Fatalf("S3Disable100Continue = %v, want %v", got, tc.want)
			}
		})
	}
}
