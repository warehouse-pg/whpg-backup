package integration

import (
	"os"

	"github.com/greenplum-db/gpbackup/options"
	"github.com/greenplum-db/gpbackup/restore"
	"github.com/greenplum-db/gpbackup/toc"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("restore integration tests", func() {
	Describe("CreateConnectionPool", func() {
		It("sets standard_conforming_strings on every connection when its default is off", func() {
			oldOptions, wasSet := os.LookupEnv("PGOPTIONS")
			Expect(os.Setenv("PGOPTIONS", "-c standard_conforming_strings=off")).To(Succeed())
			defer func() {
				if wasSet {
					_ = os.Setenv("PGOPTIONS", oldOptions)
				} else {
					_ = os.Unsetenv("PGOPTIONS")
				}
			}()
			Expect(restoreCmdFlags.Set(options.JOBS, "2")).To(Succeed())
			defer restore.SetConnection(connectionPool)

			restore.CreateConnectionPool("postgres")

			// Fails with a division by zero when the setting is off
			check := []toc.StatementWithType{{Statement: `
				SELECT 1 / (CASE current_setting('standard_conforming_strings') WHEN 'on' THEN 1 ELSE 0 END)`}}
			for connNum := 0; connNum < 2; connNum++ {
				Expect(restore.ExecuteStatements(check, nil, false, connNum)).To(BeZero())
			}
		})
	})
})
