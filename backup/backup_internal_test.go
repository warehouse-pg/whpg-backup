package backup

import (
	"errors"
	"os"
	"path"
	"sync"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/greenplum-db/gpbackup/filepath"
	"github.com/greenplum-db/gpbackup/options"
	"github.com/greenplum-db/gpbackup/utils"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/spf13/pflag"
	"github.com/warehouse-pg/common-go-libs/cluster"
	"github.com/warehouse-pg/common-go-libs/testhelper"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gbytes"
)

var _ = Describe("backup internal tests", func() {
	var log *Buffer
	BeforeEach(func() {
		_, _, log = testhelper.SetupTestLogger()
	})

	Describe("backupData", func() {
		It("returns successfully immediately if there is no table data to backup", func() {
			emptyTableSlice := make([]Table, 0)

			backupData(emptyTableSlice)
			Expect(string(log.Contents())).To(ContainSubstring("Data backup complete"))
		})
	})

	Describe("DoCleanup", func() {
		BeforeEach(func() {
			cmdFlags = pflag.NewFlagSet("gpbackup", pflag.ExitOnError)
			SetCmdFlags(cmdFlags)

			CleanupGroup = &sync.WaitGroup{}
			CleanupGroup.Add(1)

			wasTerminated = false
		})

		It("does not panic when globalCluster is nil and single-data-file is set", func() {
			globalCluster = nil
			globalFPInfo = filepath.FilePathInfo{Timestamp: "20170101010101"}
			connectionPool = nil
			backupReport = nil
			_ = cmdFlags.Set(options.SINGLE_DATA_FILE, "true")
			_ = cmdFlags.Set(options.NO_HISTORY, "true")

			DoCleanup(true)
		})

		It("does not panic when backupReport is nil and no-history is not set", func() {
			globalFPInfo = filepath.FilePathInfo{Timestamp: "20170101010101"}
			connectionPool = nil
			backupReport = nil
			_ = cmdFlags.Set(options.NO_HISTORY, "false")

			DoCleanup(true)
		})

		It("does not panic when all globals are nil", func() {
			globalCluster = nil
			globalFPInfo = filepath.FilePathInfo{}
			connectionPool = nil
			backupReport = nil
			_ = cmdFlags.Set(options.NO_HISTORY, "true")

			DoCleanup(true)
		})

		Describe("plugin config copies", func() {
			var executor *testhelper.TestExecutor
			var configPath string

			BeforeEach(func() {
				tempDir, err := os.MkdirTemp("", "gpbackup-plugin-config")
				Expect(err).ToNot(HaveOccurred())
				configPath = path.Join(tempDir, "20170101010101_plugin_config.yaml")

				executor = &testhelper.TestExecutor{ClusterOutput: &cluster.RemoteOutput{}}
				oldCluster, oldPluginConfig := globalCluster, pluginConfig
				globalCluster = cluster.NewCluster([]cluster.SegConfig{
					{ContentID: -1, Hostname: "coordinator", DataDir: "/data/gpseg-1"},
					{ContentID: 0, Hostname: "segment1", DataDir: "/data/gpseg0"},
				})
				globalCluster.Executor = executor
				pluginConfig = &utils.PluginConfig{ExecutablePath: "/a/b/myPlugin", ConfigPath: configPath, Options: map[string]string{}}
				DeferCleanup(func() {
					globalCluster, pluginConfig = oldCluster, oldPluginConfig
					_ = os.RemoveAll(tempDir)
				})

				globalFPInfo = filepath.FilePathInfo{}
				connectionPool = nil
				backupReport = nil
				_ = cmdFlags.Set(options.NO_HISTORY, "true")
			})

			It("are removed from all hosts when the backup did not finish normally", func() {
				pluginConfig.CopyPluginConfigToAllHosts(globalCluster)

				DoCleanup(true)

				Expect(executor.NumClusterExecutions).To(Equal(3))
				removeCommands := executor.ClusterCommands[2]
				Expect(removeCommands).To(HaveLen(2))
				for _, command := range removeCommands {
					Expect(command.CommandString).To(HaveSuffix("rm -rf " + path.Dir(pluginConfig.ConfigPath)))
				}
			})

			It("are removed even when an earlier cleanup step panics", func() {
				pluginConfig.CopyPluginConfigToAllHosts(globalCluster)
				// The single-data-file check reads a flag this flag set lacks, which panics
				globalFPInfo = filepath.FilePathInfo{Timestamp: "20170101010101"}
				cmdFlags = pflag.NewFlagSet("gpbackup", pflag.ContinueOnError)

				DoCleanup(true)

				Expect(string(log.Contents())).To(ContainSubstring("Encountered error during cleanup"))
				Expect(executor.NumClusterExecutions).To(Equal(3))
				removeCommands := executor.ClusterCommands[2]
				Expect(removeCommands).To(HaveLen(2))
				for _, command := range removeCommands {
					Expect(command.CommandString).To(HaveSuffix("rm -rf " + path.Dir(pluginConfig.ConfigPath)))
				}
			})

			It("are not looked for when the config was never copied", func() {
				DoCleanup(true)

				Expect(executor.NumExecutions).To(Equal(0))
			})
		})
	})
	Describe("isMissingRelationError", func() {
		It("is true for a table or schema that no longer exists", func() {
			Expect(isMissingRelationError(&pgconn.PgError{Code: PG_UNDEFINED_TABLE})).To(BeTrue())
			Expect(isMissingRelationError(&pgconn.PgError{Code: PG_INVALID_SCHEMA})).To(BeTrue())
		})
		It("is false for any other error", func() {
			Expect(isMissingRelationError(&pgconn.PgError{Code: PG_LOCK_NOT_AVAILABLE})).To(BeFalse())
			Expect(isMissingRelationError(errors.New("connection reset"))).To(BeFalse())
		})
	})
	Describe("tablesWithBackedUpData", func() {
		root := Table{Relation: Relation{Schema: "public", Name: "parted"}}
		leaf1 := Table{Relation: Relation{Schema: "public", Name: "parted_1_prt_1"},
			TableDefinition: TableDefinition{AttachPartitionInfo: AttachPartitionInfo{Relname: "public.parted_1_prt_1", Parent: "public.parted"}}}
		leaf2 := Table{Relation: Relation{Schema: "public", Name: "parted_1_prt_2"},
			TableDefinition: TableDefinition{AttachPartitionInfo: AttachPartitionInfo{Relname: "public.parted_1_prt_2", Parent: "public.parted"}}}
		other := Table{Relation: Relation{Schema: "public", Name: "other"}}
		AfterEach(func() {
			skippedDataTables = nil
		})
		It("keeps every table when no data was left out", func() {
			skippedDataTables = map[string]bool{}
			Expect(tablesWithBackedUpData([]Table{root, leaf1, leaf2, other})).To(Equal([]Table{root, leaf1, leaf2, other}))
		})
		It("leaves out a partition backed up on its own, but not its root or the other partitions", func() {
			// --leaf-partition-data: the changed partition is the table left out.
			skippedDataTables = map[string]bool{"public.parted_1_prt_2": true}
			Expect(tablesWithBackedUpData([]Table{root, leaf1, leaf2, other})).To(Equal([]Table{root, leaf1, other}))
		})
		It("leaves out a root copied with its partitions, and the partitions", func() {
			// Without --leaf-partition-data the root carries every partition's
			// rows, so none of them is restored.
			skippedDataTables = map[string]bool{"public.parted": true}
			Expect(tablesWithBackedUpData([]Table{root, leaf1, leaf2, other})).To(Equal([]Table{other}))
		})
	})
	Describe("removeWrittenFunctions", func() {
		handler := Function{Oid: 1, Schema: "public", Name: "handler"}
		other := Function{Oid: 2, Schema: "public", Name: "other"}
		// The same oid as the handler, in another catalog
		table := Table{Relation: Relation{Oid: 1, Schema: "public", Name: "handler"}}
		var metadataMap MetadataMap
		BeforeEach(func() {
			metadataMap = MetadataMap{
				handler.GetUniqueID(): ObjectMetadata{Owner: "handler_owner"},
				other.GetUniqueID():   ObjectMetadata{Owner: "other_owner"},
				table.GetUniqueID():   ObjectMetadata{Owner: "table_owner"},
			}
		})
		It("takes out the given functions and keeps the other objects in their order", func() {
			sortables := []Sortable{other, handler, table}
			Expect(removeWrittenFunctions(sortables, metadataMap, []Function{handler})).To(Equal([]Sortable{other, table}))
		})
		It("takes the metadata of the given functions out of the metadata map", func() {
			sortables := []Sortable{other, handler, table}
			removeWrittenFunctions(sortables, metadataMap, []Function{handler})
			Expect(metadataMap).To(Equal(MetadataMap{
				other.GetUniqueID(): ObjectMetadata{Owner: "other_owner"},
				table.GetUniqueID(): ObjectMetadata{Owner: "table_owner"},
			}))
		})
		It("keeps every object and its metadata when there is no function to take out", func() {
			sortables := []Sortable{other, handler, table}
			Expect(removeWrittenFunctions(sortables, metadataMap, nil)).To(Equal(sortables))
			Expect(metadataMap).To(HaveLen(3))
		})
	})
	Describe("restartBackupTransactions", func() {
		It("stops the backup when a connection cannot roll back", func() {
			savedPool := connectionPool
			defer func() { connectionPool = savedPool }()
			var mock sqlmock.Sqlmock
			connectionPool, mock = testhelper.CreateAndConnectMockDB(1)
			mock.ExpectBegin()
			connectionPool.MustBegin(0)
			mock.ExpectRollback().WillReturnError(errors.New("connection reset by peer"))

			defer testhelper.ShouldPanicWithMessage("connection reset by peer")
			restartBackupTransactions()
		})
	})
})
