package utils_test

import (
	"fmt"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/blang/semver"
	"github.com/greenplum-db/gpbackup/utils"
	"github.com/pkg/errors"
	"github.com/warehouse-pg/common-go-libs/cluster"
	"github.com/warehouse-pg/common-go-libs/iohelper"
	"github.com/warehouse-pg/common-go-libs/operating"
	"github.com/warehouse-pg/common-go-libs/testhelper"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Stands for hosts that do not answer: every cluster command blocks until release is
// closed, or panics when panics is set.
type stuckExecutor struct {
	testhelper.TestExecutor
	release chan struct{}
	panics  bool
}

func (e *stuckExecutor) ExecuteClusterCommandWithRetries(scope cluster.Scope, commandList []cluster.ShellCommand, maxAttempts int, retrySleep time.Duration) *cluster.RemoteOutput {
	if e.panics {
		panic("ssh failed")
	}
	<-e.release
	return &cluster.RemoteOutput{}
}

// Keeps the mode and the contents of each host config at the time the copy commands
// run, as CopyPluginConfigToAllHosts removes the files once they are copied.
type stagingExecutor struct {
	*testhelper.TestExecutor
	modes    map[int]os.FileMode
	contents map[int]string
}

var rsyncSource = regexp.MustCompile(`rsync -p -e ssh (\S+) `)

func (e *stagingExecutor) ExecuteClusterCommandWithRetries(scope cluster.Scope, commandList []cluster.ShellCommand, maxAttempts int, retrySleep time.Duration) *cluster.RemoteOutput {
	for _, command := range commandList {
		rs := rsyncSource.FindStringSubmatch(command.CommandString)
		if rs == nil {
			continue
		}
		info, err := os.Stat(rs[1])
		Expect(err).To(Not(HaveOccurred()))
		e.modes[command.Content] = info.Mode().Perm()
		contents, err := os.ReadFile(rs[1])
		Expect(err).To(Not(HaveOccurred()))
		e.contents[command.Content] = string(contents)
	}
	return e.TestExecutor.ExecuteClusterCommandWithRetries(scope, commandList, maxAttempts, retrySleep)
}

var _ = Describe("utils/plugin tests", func() {
	var testCluster *cluster.Cluster
	var executor testhelper.TestExecutor
	var staging *stagingExecutor
	var subject utils.PluginConfig
	var tempDir string

	BeforeEach(func() {
		operating.InitializeSystemFunctions()
		tempDir, _ = ioutil.TempDir("", "temp")
		operating.System.Stdout = stdout
		subject = utils.PluginConfig{
			ExecutablePath: "/a/b/myPlugin",
			ConfigPath:     "/tmp/my_plugin_config.yaml",
			Options:        make(map[string]string),
		}
		subject.Options = make(map[string]string)
		executor = testhelper.TestExecutor{
			ClusterOutputs: make([]*cluster.RemoteOutput, 2),
			UseLastOutput:  true,
		}
		executor.ClusterOutputs[0] = &cluster.RemoteOutput{
			Commands: []cluster.ShellCommand{
				cluster.ShellCommand{Content: -1, Stdout: utils.RequiredPluginVersion},
				cluster.ShellCommand{Content: 0, Stdout: utils.RequiredPluginVersion},
				cluster.ShellCommand{Content: 1, Stdout: utils.RequiredPluginVersion},
			},
		}
		executor.ClusterOutputs[1] = &cluster.RemoteOutput{
			Commands: []cluster.ShellCommand{
				cluster.ShellCommand{Content: -1, Stdout: "myPlugin version 1.2.3"},
				cluster.ShellCommand{Content: 0, Stdout: "myPlugin version 1.2.3"},
				cluster.ShellCommand{Content: 1, Stdout: "myPlugin version 1.2.3"},
			},
		}
		testCluster = cluster.NewCluster([]cluster.SegConfig{
			{ContentID: -1, DataDir: filepath.Join(tempDir, "seg-1"), Hostname: "coordinator", Port: 100},
			{ContentID: 0, DataDir: filepath.Join(tempDir, "seg0"), Hostname: "segment1", Port: 101},
			{ContentID: 1, DataDir: filepath.Join(tempDir, "seg1"), Hostname: "segment2", Port: 102},
		})
		staging = &stagingExecutor{TestExecutor: &executor, modes: map[int]os.FileMode{}, contents: map[int]string{}}
		testCluster.Executor = staging
	})
	AfterEach(func() {
		err := os.RemoveAll(tempDir)
		Expect(err).To(Not(HaveOccurred()))
		// Written by some tests; the host configs are removed by CopyPluginConfigToAllHosts
		_ = os.Remove("/tmp/my_plugin_config.yaml")
	})
	Describe("plugin versions via CheckPluginExistsOnAllHosts()", func() {
		It(" generates the correct commands", func() {
			operating.System.Getenv = func(key string) string {
				return "my/install/dir"
			}

			_ = subject.CheckPluginExistsOnAllHosts(testCluster)

			apiVersionCommands := executor.ClusterCommands[0]
			expectedCommand := "source my/install/dir/greenplum_path.sh && /a/b/myPlugin plugin_api_version"
			for _, shellCommands := range apiVersionCommands {
				Expect(shellCommands.CommandString).To(ContainSubstring(expectedCommand))
			}
			nativeVersionCommands := executor.ClusterCommands[1]
			expectedCommand = "source my/install/dir/greenplum_path.sh && /a/b/myPlugin --version"
			// for _, contentID := range testCluster.ContentIDs {
			// 	cmd := nativeVersionCommands[contentID]
			// 	Expect(cmd[len(cmd)-1]).To(Equal(expectedCommand))
			// }
			for _, shellCommands := range nativeVersionCommands {
				Expect(shellCommands.CommandString).To(ContainSubstring(expectedCommand))
			}
		})
	})
	Describe("creates segment-specific plugin config and copies it to all hosts", func() {
		It("appends PGPORT and the --version of the plugin", func() {
			testConfigPath := "/tmp/my_plugin_config.yaml"
			testConfigContents := `
executablepath: /tmp/fake_path
options:
    field1: 12
    field2: hello
    field3: 567
`
			err := ioutil.WriteFile(testConfigPath, []byte(testConfigContents), 0777)
			Expect(err).To(Not(HaveOccurred()))
			subject.SetBackupPluginVersion("myTimestamp", "my.test.version")
			subject.CopyPluginConfigToAllHosts(testCluster)

			Expect(executor.NumClusterExecutions).To(Equal(2))
			copyDir := regexp.QuoteMeta(filepath.Dir(subject.ConfigPath))
			cc := executor.ClusterCommands[1]
			Expect(len(cc)).To(Equal(3))
			Expect(cc[0].Content).To(Equal(-1))
			Expect(cc[0].CommandString).To(MatchRegexp(`rsync -p -e ssh \S+-1 coordinator:` + copyDir + `/my_plugin_config\.yaml$`))
			Expect(cc[1].Content).To(Equal(0))
			Expect(cc[1].CommandString).To(MatchRegexp(`rsync -p -e ssh \S+0 segment1:` + copyDir + `/my_plugin_config\.yaml$`))
			Expect(cc[2].Content).To(Equal(1))
			Expect(cc[2].CommandString).To(MatchRegexp(`rsync -p -e ssh \S+1 segment2:` + copyDir + `/my_plugin_config\.yaml$`))

			// check contents
			Expect(staging.contents[-1]).To(ContainSubstring("\n  pgport: \"100\""))
			Expect(staging.contents[-1]).To(ContainSubstring("\n  backup_plugin_version: my.test.version"))
			Expect(staging.contents[0]).To(ContainSubstring("\n  pgport: \"101\""))
			Expect(staging.contents[0]).To(ContainSubstring("\n  backup_plugin_version: my.test.version"))
			Expect(staging.contents[1]).To(ContainSubstring("\n  pgport: \"102\""))
			Expect(staging.contents[1]).To(ContainSubstring("\n  backup_plugin_version: my.test.version"))
		})
		It("makes the host configs readable by their owner only", func() {
			subject.CopyPluginConfigToAllHosts(testCluster)

			Expect(staging.modes).To(HaveLen(3))
			for _, mode := range staging.modes {
				Expect(mode).To(Equal(os.FileMode(0600)))
			}
		})
		It("removes the host configs once they are copied", func() {
			subject.CopyPluginConfigToAllHosts(testCluster)

			cc := executor.ClusterCommands[1]
			Expect(cc).To(HaveLen(3))
			for _, command := range cc {
				rs := rsyncSource.FindStringSubmatch(command.CommandString)
				Expect(rs).To(HaveLen(2))
				_, err := os.Stat(rs[1])
				Expect(os.IsNotExist(err)).To(BeTrue())
			}
		})
		It("copies to a new directory that only the owner can open, at the same path on every host", func() {
			subject.CopyPluginConfigToAllHosts(testCluster)

			copyDir := filepath.Dir(subject.ConfigPath)
			Expect(copyDir).To(MatchRegexp(`^/tmp/gpbackup_plugin_config_[0-9a-f]{16}$`))
			Expect(filepath.Base(subject.ConfigPath)).To(Equal("my_plugin_config.yaml"))
			cc := executor.ClusterCommands[0]
			Expect(cc).To(HaveLen(3))
			for _, command := range cc {
				Expect(command.CommandString).To(ContainSubstring("mkdir -m 0700 " + copyDir + " "))
			}
		})
		It("uses a directory of its own for every run", func() {
			other := utils.PluginConfig{ExecutablePath: "/a/b/myPlugin", ConfigPath: subject.ConfigPath, Options: map[string]string{}}

			subject.CopyPluginConfigToAllHosts(testCluster)
			other.CopyPluginConfigToAllHosts(testCluster)

			Expect(filepath.Dir(other.ConfigPath)).To(Not(Equal(filepath.Dir(subject.ConfigPath))))
		})
		It("creates the directory only where nothing has the name, or where an earlier attempt made it", func() {
			subject.CopyPluginConfigToAllHosts(testCluster)
			// The coordinator runs the command locally: run it in a scratch directory
			copyDir := filepath.Dir(subject.ConfigPath)
			mkdirCommand := executor.ClusterCommands[0][0].Command.Args
			Expect(mkdirCommand[:2]).To(Equal([]string{"bash", "-c"}))
			runMkdir := func(dir string) error {
				return exec.Command("bash", "-c", strings.ReplaceAll(mkdirCommand[2], copyDir, dir)).Run()
			}

			newDir := filepath.Join(tempDir, "new")
			Expect(runMkdir(newDir)).To(Succeed())
			info, err := os.Lstat(newDir)
			Expect(err).To(Not(HaveOccurred()))
			Expect(info.IsDir()).To(BeTrue())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0700)))

			// A retry after an ssh error finds the directory of the first attempt
			Expect(runMkdir(newDir)).To(Succeed())

			file := filepath.Join(tempDir, "file")
			Expect(os.WriteFile(file, []byte("executablepath: /bin/sh"), 0644)).To(Succeed())
			Expect(runMkdir(file)).To(Not(Succeed()))

			link := filepath.Join(tempDir, "link")
			Expect(os.Symlink(newDir, link)).To(Succeed())
			Expect(runMkdir(link)).To(Not(Succeed()))
		})
		It("fails when the directory cannot be created on a host", func() {
			executor.ClusterOutputs = nil
			executor.ClusterOutput = &cluster.RemoteOutput{NumErrors: 1}

			defer testhelper.ShouldPanicWithMessage("Unable to create plugin config directory /tmp/gpbackup_plugin_config_")
			subject.CopyPluginConfigToAllHosts(testCluster)
		})
		It("fails when the copy to a host fails", func() {
			executor.ClusterOutputs = []*cluster.RemoteOutput{{}, {NumErrors: 1}}
			executor.UseLastOutput = false

			defer testhelper.ShouldPanicWithMessage("Unable to copy plugin config")
			subject.CopyPluginConfigToAllHosts(testCluster)
		})
		When("copying for a plugin with encryption", func() {
			It("copies the encryption key", func() {
				executor.LocalOutput = "gpbackup_fake_plugin version 1.0.1+dev.28.g00c877e"
				testConfigPath := "/tmp/my_plugin_config.yaml"
				testConfigContents := `
executablepath: /tmp/foobar
options:
    field1: 12
    field2: hello
    field3: 567
`
				err := ioutil.WriteFile(testConfigPath, []byte(testConfigContents), 0777)
				subject.Options["password_encryption"] = "on"
				mdd := testCluster.GetDirForContent(-1)
				_ = os.MkdirAll(mdd, 0777)
				secretFilePath := filepath.Join(mdd, utils.SecretKeyFile)
				secretFile := iohelper.MustOpenFileForWriting(secretFilePath)
				_, err = secretFile.Write([]byte(`gpbackup_fake_plugin: 0123456789`))
				Expect(err).To(Not(HaveOccurred()))

				subject.CopyPluginConfigToAllHosts(testCluster)

				// check contents
				Expect(staging.contents).To(HaveLen(3))
				for _, contents := range staging.contents {
					Expect(contents).To(ContainSubstring("\n  gpbackup_fake_plugin: \"0123456789\""))
				}
			})
			It("writes a stdout message when encrypt key is not found", func() {
				subject.Options["password_encryption"] = "on"
				executor.LocalOutput = "gpbackup_fake_plugin version 1.0.1+dev.28.g00c877e"
				pluginName, err := subject.GetPluginName(testCluster)
				Expect(err).To(Not(HaveOccurred()))
				errMsg := fmt.Sprintf("Cannot find encryption key for plugin %s. Please re-encrypt password(s) so that key becomes available.", pluginName)
				defer testhelper.ShouldPanicWithMessage(errMsg)
				subject.CopyPluginConfigToAllHosts(testCluster)

				Expect(string(stdout.Contents())).To(ContainSubstring(errMsg))
				Expect(string(stdout.Contents())).To(ContainSubstring(errMsg))
			})
		})
	})
	Describe("version validation", func() {
		When("version is equal to requirement", func() {
			It("succeeds", func() {
				subject.CheckPluginExistsOnAllHosts(testCluster)
			})
		})
		When("version is greater than requirement", func() {
			It("succeeds", func() {
				// add one to whatever the current required version might be
				version, _ := semver.Make(utils.RequiredPluginVersion)
				greater, _ := semver.Make(strconv.Itoa(int(version.Major)+1) + ".0.0")
				co := executor.ClusterOutputs[0].Commands
				Expect(co[0].Content).To(Equal(-1))
				co[0].Stdout = greater.String()
				Expect(co[1].Content).To(Equal(0))
				co[1].Stdout = greater.String()
				Expect(co[2].Content).To(Equal(1))
				co[2].Stdout = greater.String()

				co[1].Stdout = greater.String()
				co[2].Stdout = greater.String()

				_ = subject.CheckPluginExistsOnAllHosts(testCluster)
			})
		})
		When("version is too low", func() {
			It("panics with message", func() {
				co := executor.ClusterOutputs[0].Commands
				co[0].Stdout = "0.2.0"
				co[1].Stdout = "0.2.0"
				co[2].Stdout = "0.2.0"
				defer testhelper.ShouldPanicWithMessage("Plugin API version incorrect")

				_ = subject.CheckPluginExistsOnAllHosts(testCluster)
			})
		})
		When("version cannot be parsed", func() {
			It("panics with message", func() {
				co := executor.ClusterOutputs[0].Commands
				co[0].Stdout = "foo"
				co[1].Stdout = "foo"
				co[2].Stdout = "foo"
				defer testhelper.ShouldPanicWithMessage("Unable to parse plugin API version")

				_ = subject.CheckPluginExistsOnAllHosts(testCluster)
			})
		})
		When("version command fails", func() {
			It("panics with message", func() {
				subject.ExecutablePath = "myFailingPlugin"
				executor.ClusterOutputs[0].NumErrors = 1
				defer testhelper.ShouldPanicWithMessage("Unable to execute plugin myFailingPlugin")

				_ = subject.CheckPluginExistsOnAllHosts(testCluster)
			})
		})
		When("version inconsistent", func() {
			It("panics with message", func() {
				executor.ClusterOutputs[0].Commands[0].Stdout = "99.99.9999"
				defer testhelper.ShouldPanicWithMessage("Plugin API version is inconsistent across segments")

				_ = subject.CheckPluginExistsOnAllHosts(testCluster)
			})
		})
	})
	Describe("UsesEncryption", func() {
		It("returns false when there is no encryption in config", func() {
			Expect(subject.UsesEncryption()).To(BeFalse())
		})
		It("returns true when there is local encryption in config", func() {
			subject.Options["password_encryption"] = "on"
			Expect(subject.UsesEncryption()).To(BeTrue())
		})
		It("returns true when there is remote encryption in config", func() {
			subject.Options["replication"] = "on"
			subject.Options["remote_password_encryption"] = "on"
			Expect(subject.UsesEncryption()).To(BeTrue())
		})
	})
	Describe("GetSecretKey", func() {
		It("returns a secret key when one exists for the given name", func() {
			mdd := testCluster.GetDirForContent(-1)
			_ = os.MkdirAll(mdd, 0777)
			secretFilePath := filepath.Join(mdd, utils.SecretKeyFile)
			err := ioutil.WriteFile(secretFilePath, []byte(`gpbackup_fake_plugin: 0123456789`), 0777)
			Expect(err).To(Not(HaveOccurred()))

			key, err := utils.GetSecretKey("gpbackup_fake_plugin", mdd)

			Expect(err).To(Not(HaveOccurred()))
			Expect(key).To(Equal("0123456789"))
		})
		It("returns an error when no encrypt file exists for the given name", func() {
			mdd := testCluster.GetDirForContent(-1)

			pluginName := "gpbackup_fake_plugin"
			_, err := utils.GetSecretKey(pluginName, mdd)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal(fmt.Sprintf("Cannot find encryption key for plugin %s. Please re-encrypt password(s) so that key becomes available.", pluginName)))
		})
		It("returns an error when no key exists for the given name", func() {
			mdd := testCluster.GetDirForContent(-1)
			_ = os.MkdirAll(mdd, 0777)
			secretFilePath := filepath.Join(mdd, utils.SecretKeyFile)
			err := ioutil.WriteFile(secretFilePath, []byte(""), 0777)
			Expect(err).To(Not(HaveOccurred()))

			pluginName := "gpbackup_fake_plugin"
			_, err = utils.GetSecretKey(pluginName, mdd)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal(fmt.Sprintf("Cannot find encryption key for plugin %s. Please re-encrypt password(s) so that key becomes available.", pluginName)))
		})
		It("returns an error when encrypt file cannot be parsed", func() {
			mdd := testCluster.GetDirForContent(-1)
			_ = os.MkdirAll(mdd, 0777)
			secretFilePath := filepath.Join(mdd, utils.SecretKeyFile)
			err := ioutil.WriteFile(secretFilePath, []byte("improperlyFormattedYaml"), 0777)
			Expect(err).To(Not(HaveOccurred()))

			pluginName := "gpbackup_fake_plugin"
			_, err = utils.GetSecretKey(pluginName, mdd)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal(fmt.Sprintf("Cannot find encryption key for plugin %s. Please re-encrypt password(s) so that key becomes available.", pluginName)))
		})
	})
	Describe("DeletePluginConfig", func() {
		When("the config was copied to the hosts", func() {
			It("removes it from all hosts even though the plugin does not use encryption", func() {
				subject.CopyPluginConfigToAllHosts(testCluster)

				subject.DeletePluginConfig(testCluster, 10*time.Second)

				Expect(executor.NumClusterExecutions).To(Equal(3))
				removeCommand := "rm -rf " + filepath.Dir(subject.ConfigPath)
				cc := executor.ClusterCommands[2]
				Expect(len(cc)).To(Equal(3))
				Expect(cc[0].Content).To(Equal(-1))
				Expect(cc[0].CommandString).To(HaveSuffix(removeCommand))
				Expect(cc[1].Content).To(Equal(0))
				Expect(cc[1].CommandString).To(HaveSuffix(removeCommand))
				Expect(cc[2].Content).To(Equal(1))
				Expect(cc[2].CommandString).To(HaveSuffix(removeCommand))
			})
		})
		When("the config was never copied", func() {
			It("does not send a cluster command, so the user's own file is never removed", func() {
				subject.DeletePluginConfig(testCluster, 10*time.Second)

				Expect(executor.NumExecutions).To(Equal(0))
			})
		})
		When("a host does not answer", func() {
			It("gives up after the timeout", func() {
				subject.CopyPluginConfigToAllHosts(testCluster)
				stuck := &stuckExecutor{release: make(chan struct{})}
				defer close(stuck.release)
				testCluster.Executor = stuck

				start := time.Now()
				subject.DeletePluginConfig(testCluster, time.Second)

				Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))
				Expect(string(logfile.Contents())).To(ContainSubstring(fmt.Sprintf("Timeout of 1s reached while removing plugin config %s from all hosts.", subject.ConfigPath)))
			})
		})
		When("removing the copies panics", func() {
			It("logs the error instead of passing the panic on", func() {
				subject.CopyPluginConfigToAllHosts(testCluster)
				testCluster.Executor = &stuckExecutor{panics: true}

				subject.DeletePluginConfig(testCluster, 10*time.Second)

				Expect(string(logfile.Contents())).To(ContainSubstring(fmt.Sprintf("Unable to remove plugin config %s from all hosts: ssh failed", subject.ConfigPath)))
			})
		})
	})
	Describe("GetPluginName", func() {
		It("make the correct plugin call, parses out plugin name correctly, and returns it", func() {
			executor.LocalOutput = "gpbackup_fake_plugin version 1.0.1+dev.28.g00c877e"
			pluginName, err := subject.GetPluginName(testCluster)

			Expect(err).To(Not(HaveOccurred()))
			Expect(executor.LocalCommands[0]).To(Equal("/a/b/myPlugin --version"))
			Expect(pluginName).To(Equal("gpbackup_fake_plugin"))
		})
		It("encountered an error running plugin command", func() {
			executor.LocalError = errors.New("error executing plugin")
			pluginName, err := subject.GetPluginName(testCluster)

			Expect(pluginName).To(Equal(""))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("ERROR: Failed to get plugin name. Failed with error: error executing plugin"))
		})
		It("did not recieve expected information from plugin", func() {
			executor.LocalOutput = "bad output"
			pluginName, err := subject.GetPluginName(testCluster)

			Expect(pluginName).To(Equal(""))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("Unexpected plugin version format: \"bad output\"\nExpected: \"[plugin_name] version [git_version]\""))
		})
	})
	Describe("ReadPluginConfig", func() {
		It("returns an error if executablepath is not specified", func() {
			operating.System.ReadFile = func(string) ([]byte, error) {
				return []byte(`options:
 hostname: "myhostname"`), nil
			}

			_, err := utils.ReadPluginConfig("myconfigpath")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("executablepath is required in config file"))
		})
		It("returns an error if additional fields are present on the root level", func() {
			operating.System.ReadFile = func(string) ([]byte, error) {
				return []byte(`executablepath: "/usr/local/gpdb/bin/gpbackup_ddboost_plugin"
options:
hostname: "myhostname"`), nil
			}

			_, err := utils.ReadPluginConfig("myconfigpath")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("plugin config file is formatted incorrectly"))
		})
	})
	Describe("DeleteBackup", func() {
		It("invokes the plugin's delete_backup command with the config path and timestamp", func() {
			scriptPath := filepath.Join(tempDir, "fake_plugin.sh")
			outputPath := filepath.Join(tempDir, "fake_plugin_out.txt")
			script := fmt.Sprintf("#!/bin/bash\necho \"$@\" > %s\n", outputPath)
			Expect(ioutil.WriteFile(scriptPath, []byte(script), 0755)).To(Succeed())

			subject.ExecutablePath = scriptPath
			err := subject.DeleteBackup("20260101010101")
			Expect(err).To(Not(HaveOccurred()))

			contents, err := ioutil.ReadFile(outputPath)
			Expect(err).To(Not(HaveOccurred()))
			Expect(strings.TrimSpace(string(contents))).To(Equal(fmt.Sprintf("delete_backup %s 20260101010101", subject.ConfigPath)))
		})

		It("returns an error including the plugin's output when the plugin fails", func() {
			scriptPath := filepath.Join(tempDir, "fake_plugin.sh")
			script := "#!/bin/bash\necho \"delete failed\" 1>&2\nexit 1\n"
			Expect(ioutil.WriteFile(scriptPath, []byte(script), 0755)).To(Succeed())

			subject.ExecutablePath = scriptPath
			err := subject.DeleteBackup("20260101010101")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("delete failed"))
		})
	})
})
