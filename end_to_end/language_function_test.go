package end_to_end_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/warehouse-pg/common-go-libs/dbconn"
	"github.com/warehouse-pg/common-go-libs/testhelper"
)

var _ = Describe("procedural language function end to end tests", func() {
	BeforeEach(func() {
		end_to_end_setup()
	})
	AfterEach(func() {
		end_to_end_teardown()
	})

	It("restores a language whose handler function is in a user schema", func() {
		if useOldBackupVersion {
			Skip("An older gpbackup writes the handler function twice")
		}
		dropObjects := func() {
			for _, conn := range []*dbconn.DBConn{backupConn, restoreConn} {
				conn.Exec("DROP LANGUAGE IF EXISTS lang_e2e CASCADE")
				conn.Exec("DROP FUNCTION IF EXISTS public.lang_e2e_handler()")
			}
			backupConn.Exec("DROP ROLE IF EXISTS lang_e2e_owner")
		}
		dropObjects()
		defer dropObjects()

		// The function and the language have different owners, and the
		// function has privileges of its own
		testhelper.AssertQueryRuns(backupConn, "CREATE ROLE lang_e2e_owner")
		testhelper.AssertQueryRuns(backupConn, `CREATE FUNCTION public.lang_e2e_handler() RETURNS language_handler
			AS '$libdir/plpgsql', 'plpgsql_call_handler' LANGUAGE C`)
		testhelper.AssertQueryRuns(backupConn, "CREATE LANGUAGE lang_e2e HANDLER public.lang_e2e_handler")
		testhelper.AssertQueryRuns(backupConn, "ALTER LANGUAGE lang_e2e OWNER TO lang_e2e_owner")
		testhelper.AssertQueryRuns(backupConn, "GRANT EXECUTE ON FUNCTION public.lang_e2e_handler() TO lang_e2e_owner")

		output := gpbackup(gpbackupPath, backupHelperPath,
			"--backup-dir", backupDir,
			"--metadata-only")
		timestamp := getBackupTimestamp(string(output))

		metadata := string(getMetdataFileContents(backupDir, timestamp, "metadata.sql"))
		Expect(strings.Count(metadata, "CREATE FUNCTION public.lang_e2e_handler()")).To(Equal(1))
		Expect(strings.Count(metadata, "GRANT ALL ON FUNCTION public.lang_e2e_handler() TO lang_e2e_owner;")).To(Equal(1))

		gprestore(gprestorePath, restoreHelperPath, timestamp,
			"--redirect-db", "restoredb",
			"--backup-dir", backupDir)

		languageOwner := `SELECT pg_get_userbyid(lanowner) AS string FROM pg_language WHERE lanname = 'lang_e2e'`
		functionOwner := `SELECT pg_get_userbyid(proowner) AS string FROM pg_proc WHERE proname = 'lang_e2e_handler'`
		Expect(dbconn.MustSelectString(restoreConn, languageOwner)).To(Equal("lang_e2e_owner"))
		Expect(dbconn.MustSelectString(restoreConn, functionOwner)).To(Equal(dbconn.MustSelectString(backupConn, functionOwner)))
		functionPrivileges := `SELECT array_to_string(ARRAY(SELECT unnest(proacl)::text ORDER BY 1), ',') AS string
			FROM pg_proc WHERE proname = 'lang_e2e_handler'`
		Expect(dbconn.MustSelectString(restoreConn, functionPrivileges)).To(Equal(dbconn.MustSelectString(backupConn, functionPrivileges)))
	})
})
