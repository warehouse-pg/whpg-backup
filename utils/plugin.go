package utils

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	path "path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/blang/semver"
	"github.com/greenplum-db/gpbackup/filepath"
	"github.com/pkg/errors"
	"github.com/warehouse-pg/common-go-libs/cluster"
	"github.com/warehouse-pg/common-go-libs/gplog"
	"github.com/warehouse-pg/common-go-libs/operating"
	"gopkg.in/yaml.v2"
)

const RequiredPluginVersion = "0.3.0"
const SecretKeyFile = ".encrypt"

type PluginConfig struct {
	ExecutablePath      string            `yaml:"executablepath"`
	ConfigPath          string            `yaml:"-"`
	Options             map[string]string `yaml:"options"`
	backupPluginVersion string            `yaml:"-"`
	copyDir             string            `yaml:"-"`
}

type PluginScope string

// The COORDINATOR and MASTER scopes are identical in function, we just support
// both so that creators of existing plugins as of GPDB 6 need not (re)write
// them to support the GPDB 7 verbiage.  Plugin code should use COORDINATOR when
// carrying out internal functionality, but check for both COORDINATOR and MASTER
// when expecting external input.
const (
	COORDINATOR  PluginScope = "coordinator"
	MASTER       PluginScope = "master"
	SEGMENT_HOST PluginScope = "segment_host"
	SEGMENT      PluginScope = "segment"
)

func ReadPluginConfig(configFile string) (*PluginConfig, error) {
	gplog.Info("Reading Plugin Config %s", configFile)
	config := &PluginConfig{}
	contents, err := operating.System.ReadFile(configFile)
	if err != nil {
		return nil, err
	}
	err = yaml.UnmarshalStrict(contents, config)
	if err != nil {
		return nil, errors.New("plugin config file is formatted incorrectly")
	}
	if config.ExecutablePath == "" {
		return nil, errors.New("executablepath is required in config file")
	}
	if config.Options == nil {
		config.Options = make(map[string]string)
	}
	config.ExecutablePath = os.ExpandEnv(config.ExecutablePath)
	err = ValidateFullPath(config.ExecutablePath)
	if err != nil {
		return nil, err
	}
	config.ConfigPath = configFile
	return config, nil
}

func (plugin *PluginConfig) BackupFile(filenamePath string) error {
	command := fmt.Sprintf("%s backup_file %s %s", plugin.ExecutablePath, plugin.ConfigPath, filenamePath)
	gplog.Debug("%s", command)
	output, err := exec.Command(plugin.ExecutablePath, "backup_file", plugin.ConfigPath, filenamePath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ERROR: Plugin failed to process %s. %s", filenamePath, string(output))
	}
	err = operating.System.Chmod(filenamePath, 0755)
	return err
}

func (plugin *PluginConfig) MustBackupFile(filenamePath string) {
	err := plugin.BackupFile(filenamePath)
	gplog.FatalOnError(err)
}

func (plugin *PluginConfig) DeleteBackup(timestamp string) error {
	command := fmt.Sprintf("%s delete_backup %s %s", plugin.ExecutablePath, plugin.ConfigPath, timestamp)
	gplog.Debug("%s", command)
	output, err := exec.Command(plugin.ExecutablePath, "delete_backup", plugin.ConfigPath, timestamp).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ERROR: Plugin failed to delete backup %s. %s", timestamp, string(output))
	}
	return nil
}

func (plugin *PluginConfig) MustRestoreFile(filenamePath string) {
	directory, _ := path.Split(filenamePath)
	err := operating.System.MkdirAll(directory, 0755)
	gplog.FatalOnError(err)
	command := fmt.Sprintf("%s restore_file %s %s", plugin.ExecutablePath, plugin.ConfigPath, filenamePath)
	gplog.Debug("%s", command)
	output, err := exec.Command(plugin.ExecutablePath, "restore_file", plugin.ConfigPath, filenamePath).CombinedOutput()
	gplog.FatalOnError(err, string(output))
}

func (plugin *PluginConfig) CheckPluginExistsOnAllHosts(c *cluster.Cluster) string {
	plugin.checkPluginAPIVersion(c)

	return plugin.getPluginNativeVersion(c)
}

func (plugin *PluginConfig) checkPluginAPIVersion(c *cluster.Cluster) {
	command := fmt.Sprintf("source %s/greenplum_path.sh && %s plugin_api_version",
		operating.System.Getenv("GPHOME"), plugin.ExecutablePath)
	remoteOutput := c.GenerateAndExecuteCommand(
		"Checking plugin api version on all hosts",
		cluster.ON_HOSTS&cluster.INCLUDE_COORDINATOR,
		func(contentID int) string {
			return command
		})
	gplog.Debug("%s", command)
	c.CheckClusterError(
		remoteOutput,
		fmt.Sprintf("Unable to execute plugin %s", plugin.ExecutablePath),
		func(contentID int) string {
			return fmt.Sprintf("Unable to execute plugin %s", plugin.ExecutablePath)
		})
	requiredVersion, err := semver.Make(RequiredPluginVersion)
	if err != nil {
		gplog.Fatal(fmt.Errorf("cannot parse hardcoded internal string of required version: %s",
			err.Error()), RequiredPluginVersion)
	}
	numIncorrect := 0
	var pluginVersion string
	var version semver.Version
	index := 0
	for contentID, cmd := range remoteOutput.Commands {
		// check consistency of plugin version across all segments
		tempPluginVersion := strings.TrimSpace(cmd.Stdout)
		if pluginVersion != "" && tempPluginVersion != "" {
			if pluginVersion != tempPluginVersion {
				gplog.Verbose("Plugin %s on content ID %v with API version %s is not consistent "+
					"with version on another segment", plugin.ExecutablePath, contentID, version)
				cluster.LogFatalClusterError("Plugin API version is inconsistent "+
					"across segments; please reinstall plugin across segments",
					cluster.ON_HOSTS&cluster.INCLUDE_COORDINATOR, numIncorrect)
			}
		}

		pluginVersion = tempPluginVersion
		version, err = semver.Make(pluginVersion)
		if err != nil {
			gplog.Fatal(fmt.Errorf("ERROR: Unable to parse plugin API version: %s", err.Error()), "")
		}
		if !version.GE(requiredVersion) {
			gplog.Verbose("Plugin %s API version %s is not compatible with supported API "+
				"version %s", plugin.ExecutablePath, version, requiredVersion)
			numIncorrect++
		}
		index++
	}
	if numIncorrect > 0 {
		cluster.LogFatalClusterError("Plugin API version incorrect",
			cluster.ON_HOSTS|cluster.INCLUDE_COORDINATOR, numIncorrect)
	}
}

func (plugin *PluginConfig) getPluginNativeVersion(c *cluster.Cluster) string {
	command := fmt.Sprintf("source %s/greenplum_path.sh && %s --version",
		operating.System.Getenv("GPHOME"), plugin.ExecutablePath)
	remoteOutput := c.GenerateAndExecuteCommand(
		"Checking plugin version on all hosts",
		cluster.ON_HOSTS|cluster.INCLUDE_COORDINATOR,
		func(contentID int) string {
			return command
		})
	gplog.Debug("%s", command)
	c.CheckClusterError(
		remoteOutput,
		fmt.Sprintf("Unable to execute plugin %s", plugin.ExecutablePath),
		func(contentID int) string {
			return fmt.Sprintf("Unable to execute plugin %s", plugin.ExecutablePath)
		})
	numIncorrect := 0
	var pluginVersion string
	index := 0
	badPluginVersion := ""
	var parts []string
	for contentID, cmd := range remoteOutput.Commands {
		tempPluginVersion := strings.TrimSpace(cmd.Stdout)
		// check consistency of plugin version across all segments
		if pluginVersion != "" && tempPluginVersion != "" {
			if pluginVersion != tempPluginVersion {
				gplog.Verbose("Plugin %s on content ID %v with --version %s is not consistent "+
					"with version on another segment", plugin.ExecutablePath, contentID, pluginVersion)
				cluster.LogFatalClusterError("Plugin --version is inconsistent "+
					"across segments; please reinstall plugin across segments",
					cluster.ON_HOSTS&cluster.INCLUDE_COORDINATOR, numIncorrect)
			}
		}

		parts = strings.Split(tempPluginVersion, " ")
		if len(parts) < 3 {
			numIncorrect++
			badPluginVersion = tempPluginVersion
		} else {
			pluginVersion = tempPluginVersion
		}
		index++
	}
	if numIncorrect > 0 || pluginVersion == "" {
		cluster.LogFatalClusterError(fmt.Sprintf("Plugin --version response '%s' incorrect", badPluginVersion),
			cluster.ON_HOSTS&cluster.INCLUDE_COORDINATOR, numIncorrect)
	}
	return parts[2]
}

/*-----------------------------Hooks------------------------------------------*/

func (plugin *PluginConfig) SetupPluginForBackup(c *cluster.Cluster, fpInfo filepath.FilePathInfo) {
	const command = "setup_plugin_for_backup"
	const verboseCommandMsg = "Running plugin setup for backup on %s"
	plugin.executeHook(c, verboseCommandMsg, command, fpInfo, false)
}

func (plugin *PluginConfig) SetupPluginForRestore(c *cluster.Cluster, fpInfo filepath.FilePathInfo) {
	const command = "setup_plugin_for_restore"
	const verboseCommandMsg = "Running plugin setup for restore on %s"
	plugin.executeHook(c, verboseCommandMsg, command, fpInfo, false)
}

func (plugin *PluginConfig) CleanupPluginForBackup(c *cluster.Cluster, fpInfo filepath.FilePathInfo) {
	const command = "cleanup_plugin_for_backup"
	const verboseCommandMsg = "Running plugin cleanup for backup on %s"
	plugin.executeHook(c, verboseCommandMsg, command, fpInfo, true)
}

func (plugin *PluginConfig) CleanupPluginForRestore(c *cluster.Cluster, fpInfo filepath.FilePathInfo) {
	const command = "cleanup_plugin_for_restore"
	const verboseCommandMsg = "Running plugin cleanup for restore on %s"
	plugin.executeHook(c, verboseCommandMsg, command, fpInfo, true)
}

func (plugin *PluginConfig) executeHook(c *cluster.Cluster, verboseCommandMsg string,
	command string, fpInfo filepath.FilePathInfo, noFatal bool) {

	// Execute command once on coordinator
	scope := MASTER
	_, _ = plugin.buildHookErrorMsgAndFunc(command, scope)
	coordinatorContentID := -1
	coordinatorOutput, coordinatorErr := c.ExecuteLocalCommand(
		plugin.buildHookString(command, fpInfo, scope, coordinatorContentID))
	if coordinatorErr != nil {
		if noFatal {
			gplog.Error("%s", coordinatorOutput)
			return
		}
		gplog.Fatal(coordinatorErr, "%s", coordinatorOutput)
	}

	// Execute command once on each segment host
	scope = SEGMENT_HOST
	hookFunc := plugin.buildHookFunc(command, fpInfo, scope)
	verboseErrorMsg, errorMsgFunc := plugin.buildHookErrorMsgAndFunc(command, scope)
	verboseCommandHostCoordinatorMsg := fmt.Sprintf(verboseCommandMsg, "segment hosts")
	remoteOutput := c.GenerateAndExecuteCommand(verboseCommandHostCoordinatorMsg, cluster.ON_HOSTS, hookFunc)
	gplog.Debug("Execute Hook: %s", command)
	c.CheckClusterError(remoteOutput, verboseErrorMsg, errorMsgFunc, noFatal)

	// Execute command once for each segment
	scope = SEGMENT
	hookFunc = plugin.buildHookFunc(command, fpInfo, scope)
	verboseErrorMsg, errorMsgFunc = plugin.buildHookErrorMsgAndFunc(command, scope)
	verboseCommandSegMsg := fmt.Sprintf(verboseCommandMsg, "segments")
	remoteOutput = c.GenerateAndExecuteCommand(verboseCommandSegMsg, cluster.ON_SEGMENTS, hookFunc)
	c.CheckClusterError(remoteOutput, verboseErrorMsg, errorMsgFunc, noFatal)
}

func (plugin *PluginConfig) buildHookFunc(command string,
	fpInfo filepath.FilePathInfo, scope PluginScope) func(int) string {
	return func(contentID int) string {
		return plugin.buildHookString(command, fpInfo, scope, contentID)
	}
}

func (plugin *PluginConfig) buildHookString(command string,
	fpInfo filepath.FilePathInfo, scope PluginScope, contentID int) string {
	contentIDStr := ""
	if scope == COORDINATOR || scope == MASTER || scope == SEGMENT {
		contentIDStr = fmt.Sprintf(`\"%d\"`, contentID)
	}

	backupDir := fpInfo.GetDirForContent(contentID)
	return fmt.Sprintf("source %s/greenplum_path.sh && %s %s %s %s %s %s",
		operating.System.Getenv("GPHOME"), plugin.ExecutablePath, command,
		plugin.ConfigPath, backupDir, scope, contentIDStr)
}

func (plugin *PluginConfig) buildHookErrorMsgAndFunc(command string,
	scope PluginScope) (string, func(int) string) {
	errorMsg := fmt.Sprintf("Unable to execute command: %s at: %s, on: %s",
		command, plugin.ExecutablePath, scope)
	return errorMsg, func(contentID int) string {
		return errorMsg
	}
}

/*---------------------------------------------------------------------------------------------------*/

func (plugin *PluginConfig) CopyPluginConfigToAllHosts(c *cluster.Cluster) {
	// create a unique config file per segment in order to convey the PGPORT for the segment
	// to the plugin.  At some point in the future, the plugin MAY be able to get PGPORT as
	// an environmental var, at which time the code to write *specific* config files per segment
	// can be removed
	var command string
	rsync_exists := CommandExists("rsync")
	if !rsync_exists {
		gplog.Fatal(errors.New("Failed to find rsync on PATH. Please ensure rsync is installed."), "")
	}
	copyDir, err := newPluginConfigCopyDir()
	gplog.FatalOnError(err)
	// Set before creating it, so that a copy that fails part-way is still cleaned up.
	// From here on the plugin, the helpers and the hooks use the copy, at the same
	// path on every host.
	plugin.copyDir = copyDir
	plugin.ConfigPath = path.Join(copyDir, path.Base(plugin.ConfigPath))
	plugin.createCopyDirOnAllHosts(c)

	var hostConfigFiles []string
	defer func() {
		for _, hostConfigFile := range hostConfigFiles {
			_ = os.Remove(hostConfigFile)
		}
	}()
	remoteOutput := c.GenerateAndExecuteCommand(
		"Copying plugin config to all hosts",
		cluster.ON_LOCAL|cluster.ON_HOSTS|cluster.INCLUDE_COORDINATOR,
		func(contentIDForSegmentOnHost int) string {
			hostConfigFile := plugin.createHostPluginConfig(contentIDForSegmentOnHost, c)
			hostConfigFiles = append(hostConfigFiles, hostConfigFile)
			// -p carries the owner-only mode of the source over to the copy, instead of
			// leaving it to the remote umask. Nothing follows rsync, so a failed copy
			// fails the command, and the run.
			command = fmt.Sprintf("rsync -p -e ssh %s %s:%s", hostConfigFile,
				c.GetHostForContent(contentIDForSegmentOnHost), plugin.ConfigPath)
			return command
		})
	gplog.Debug("%s", command)
	errMsg := "Unable to copy plugin config"
	c.CheckClusterError(
		remoteOutput,
		errMsg,
		func(contentID int) string {
			return errMsg
		},
	)
}

// The copies go to a directory under /tmp that is new for each run. Its name has a
// random part, so that two runs never share it.
func newPluginConfigCopyDir() (string, error) {
	token := make([]byte, 8)
	if _, err := rand.Read(token); err != nil {
		return "", errors.Wrap(err, "Unable to generate a name for the plugin config directory")
	}
	return path.Join("/tmp", "gpbackup_plugin_config_"+hex.EncodeToString(token)), nil
}

// Creates the directory for the copies on every host, accessible by its owner only.
func (plugin *PluginConfig) createCopyDirOnAllHosts(c *cluster.Cluster) {
	// mkdir fails when the name exists, whoever created it. The command is retried
	// after an ssh error, so a directory may already be there from an earlier attempt:
	// accept it only when it is a directory, not a link, and the current user owns it.
	command := fmt.Sprintf("mkdir -m 0700 %[1]s || { [ -d %[1]s ] && [ ! -L %[1]s ] && [ -O %[1]s ]; }", plugin.copyDir)
	remoteOutput := c.GenerateAndExecuteCommand(
		"Creating plugin config directory on all hosts",
		cluster.ON_HOSTS|cluster.INCLUDE_COORDINATOR,
		func(contentIDForSegmentOnHost int) string {
			return command
		})
	gplog.Debug("%s", command)
	errMsg := fmt.Sprintf("Unable to create plugin config directory %s", plugin.copyDir)
	c.CheckClusterError(
		remoteOutput,
		errMsg,
		func(contentID int) string {
			return errMsg
		},
	)
}

// Removes the copies made by CopyPluginConfigToAllHosts. The file the user passed
// in is left alone: nothing is removed unless a copy was made.
//
// This runs at the end of cleanup, also after a signal, so it must not hold up the
// exit or panic: it gives up after timeout when a host does not answer, and a
// failure is only logged.
func (plugin *PluginConfig) DeletePluginConfig(c *cluster.Cluster, timeout time.Duration) {
	if plugin.copyDir == "" {
		return
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if err := recover(); err != nil {
				gplog.Warn("Unable to remove plugin config %s from all hosts: %v", plugin.ConfigPath, err)
			}
		}()
		plugin.deletePluginConfigOnAllHosts(c)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		gplog.Warn("Timeout of %ds reached while removing plugin config %s from all hosts.", int(timeout.Seconds()), plugin.ConfigPath)
	}
}

func (plugin *PluginConfig) deletePluginConfigOnAllHosts(c *cluster.Cluster) {
	verboseMsg := "Removing plugin config from all hosts"
	scope := cluster.ON_HOSTS | cluster.INCLUDE_COORDINATOR
	command := fmt.Sprintf("rm -rf %s", plugin.copyDir)
	f := func(contentIDForSegmentOnHost int) string {
		return command
	}
	remoteOutput := c.GenerateAndExecuteCommand(verboseMsg, scope, f)
	gplog.Debug("%s", command)
	errMsg := "Unable to remove plugin config"
	c.CheckClusterError(
		remoteOutput,
		errMsg,
		func(contentID int) string {
			return errMsg
		},
		true,
	)
}

// Creates a valid segment-specific plugin configuration file with unique name
func (plugin *PluginConfig) createHostPluginConfig(contentIDForSegmentOnHost int,
	c *cluster.Cluster) string {
	// copy "general" config file to temp, and add segment-specific PGPORT value

	// add current pgport as attribute
	plugin.Options["pgport"] = strconv.Itoa(c.GetPortForContent(contentIDForSegmentOnHost))
	plugin.Options["backup_plugin_version"] = plugin.BackupPluginVersion()
	if plugin.UsesEncryption() {
		pluginName, err := plugin.GetPluginName(c)
		if err != nil {
			_, _ = fmt.Fprintf(operating.System.Stdout, "%s", err.Error())
			gplog.Fatal(nil, "%s", err.Error())
		}

		secret, err := GetSecretKey(pluginName, c.GetDirForContent(-1))
		if err != nil {
			_, _ = fmt.Fprintf(operating.System.Stdout, "%s", err.Error())
			gplog.Fatal(nil, "%s", err.Error())
		}
		plugin.Options[pluginName] = secret
	}
	out, err := yaml.Marshal(plugin)
	gplog.FatalOnError(err)

	// A new file, owner-only, under a random name in the temporary directory. It is
	// created last and removed if writing it fails, so that a failure leaves nothing
	// behind: the caller removes only the files this returns.
	file, err := os.CreateTemp("", path.Base(plugin.ConfigPath)+"_*_"+strconv.Itoa(contentIDForSegmentOnHost))
	gplog.FatalOnError(err)
	segmentSpecificConfigFile := file.Name()
	bytes, err := file.Write(out)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(segmentSpecificConfigFile)
		gplog.FatalOnError(err)
	}
	gplog.Debug("Wrote %d bytes to plugin config %s", bytes, segmentSpecificConfigFile)
	return segmentSpecificConfigFile
}

func GetSecretKey(pluginName string, mdd string) (string, error) {
	secretFilePath := path.Join(mdd, SecretKeyFile)
	contents, err := operating.System.ReadFile(secretFilePath)

	errMsg := fmt.Sprintf("Cannot find encryption key for plugin %s. "+
		"Please re-encrypt password(s) so that key becomes available.", pluginName)
	if err != nil {
		return "", errors.New(errMsg)
	}
	keys := make(map[string]string)
	_ = yaml.Unmarshal(contents, keys) // if error happens, we catch it because no keys exist
	key, exists := keys[pluginName]
	if !exists {
		return "", errors.New(errMsg)
	}
	return key, nil

}

func (plugin *PluginConfig) BackupSegmentTOCs(c *cluster.Cluster, fpInfo filepath.FilePathInfo) {
	var command string
	remoteOutput := c.GenerateAndExecuteCommand("Waiting for remaining data to be uploaded to plugin destination",
		cluster.ON_SEGMENTS,
		func(contentID int) string {
			tocFile := fpInfo.GetSegmentTOCFilePath(contentID)
			errorFile := fmt.Sprintf("%s_error", fpInfo.GetSegmentPipeFilePath(contentID))
			command = fmt.Sprintf(`while [[ ! -f "%s" && ! -f "%s" ]]; do sleep 1; done; ls "%s"`, tocFile, errorFile, tocFile)
			return command
		})
	gplog.Debug("%s", command)
	c.CheckClusterError(remoteOutput, "Error occurred in gpbackup_helper", func(contentID int) string {
		return "See gpAdminLog for gpbackup_helper on segment host for details: Error occurred with plugin"
	})

	remoteOutput = c.GenerateAndExecuteCommand("Processing segment TOC files with plugin", cluster.ON_SEGMENTS,
		func(contentID int) string {
			tocFile := fpInfo.GetSegmentTOCFilePath(contentID)
			return fmt.Sprintf("source %s/greenplum_path.sh && %s backup_file %s %s && "+
				"chmod 0755 %s", operating.System.Getenv("GPHOME"), plugin.ExecutablePath, plugin.ConfigPath, tocFile, tocFile)
		})
	c.CheckClusterError(remoteOutput, "Unable to process segment TOC files using plugin", func(contentID int) string {
		return "See gpAdminLog for gpbackup_helper on segment host for details: Error occurred with plugin"
	})
}

func (plugin *PluginConfig) RestoreSegmentTOCs(c *cluster.Cluster, fpInfo filepath.FilePathInfo, origSize int, destSize int, batches int) {
	var command string
	for b := 0; b < batches; b++ {
		remoteOutput := c.GenerateAndExecuteCommand("Processing segment TOC files with plugin", cluster.ON_SEGMENTS, func(contentID int) string {
			origContent := contentID + b*destSize
			if origContent >= origSize { // Don't try to restore files for contents that aren't part of the backup set
				return ""
			}
			tocFile := fpInfo.GetSegmentTOCFilePath(contentID)
			// Restore the filename with the origin content to the directory with the destination content
			tocFile = strings.ReplaceAll(tocFile, fmt.Sprintf("gpbackup_%d", contentID), fmt.Sprintf("gpbackup_%d", origContent))
			command = fmt.Sprintf("mkdir -p %s && source %s/greenplum_path.sh && %s restore_file %s %s",
				fpInfo.GetDirForContent(contentID), operating.System.Getenv("GPHOME"),
				plugin.ExecutablePath, plugin.ConfigPath, tocFile)
			return command
		})
		gplog.Debug("%s", command)
		c.CheckClusterError(remoteOutput, "Unable to process segment TOC files using plugin", func(contentID int) string {
			return fmt.Sprintf("Unable to process segment TOC files using plugin")
		})
	}
}

func (plugin *PluginConfig) UsesEncryption() bool {
	return plugin.Options["password_encryption"] == "on" ||
		(plugin.Options["replication"] == "on" && plugin.Options["remote_password_encryption"] == "on")
}

func (plugin *PluginConfig) GetPluginName(c *cluster.Cluster) (pluginName string, err error) {
	pluginCall := fmt.Sprintf("%s --version", plugin.ExecutablePath)
	output, err := c.ExecuteLocalCommand(pluginCall)
	if err != nil {
		return "", fmt.Errorf("ERROR: Failed to get plugin name. Failed with error: %s", err.Error())
	}

	// expects the output to be in "[plugin_name] version [git_version]"
	s := strings.Split(output, " ")
	if len(s) != 3 {
		return "", fmt.Errorf("Unexpected plugin version format: "+
			"\"%s\"\nExpected: \"[plugin_name] version [git_version]\"", strings.Join(s, " "))
	}

	return s[0], nil
}

func (plugin *PluginConfig) BackupPluginVersion() string {
	return plugin.backupPluginVersion
}

func (plugin *PluginConfig) SetBackupPluginVersion(timestamp string, historicalPluginVersion string) {
	if historicalPluginVersion == "" {
		gplog.Warn("cannot recover plugin version from history using timestamp %s, "+
			"so using current plugin version. This is fine unless there is a backwards "+
			"compatibility consideration within the plugin", timestamp)
		plugin.backupPluginVersion = ""
	} else {
		plugin.backupPluginVersion = historicalPluginVersion
	}
}

func (plugin *PluginConfig) CanRestoreSubset() bool {
	return (plugin.Options["restore_subset"] == "on") ||
		(strings.HasSuffix(plugin.ExecutablePath, "ddboost_plugin") &&
			plugin.Options["restore_subset"] != "off")
}
