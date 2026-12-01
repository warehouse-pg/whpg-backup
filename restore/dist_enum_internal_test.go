package restore

import (
	"github.com/greenplum-db/gpbackup/toc"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("markTablesDistributedByEnum", func() {
	var dataEntries map[string][]toc.CoordinatorDataEntry
	BeforeEach(func() {
		dataEntries = map[string][]toc.CoordinatorDataEntry{
			"20261130000000": {
				{Schema: "public", Name: "plain"},
				{Schema: "public", Name: `"json"`},
				{Schema: `"Mixed Schema"`, Name: `"Quoted ""name"""`},
				{Schema: "public", Name: "not_enum"},
			},
			"20261130000001": {
				{Schema: "public", Name: "marked", DistByEnum: true},
			},
		}
	})
	distByEnum := func() map[string]bool {
		result := make(map[string]bool)
		for _, entries := range dataEntries {
			for _, entry := range entries {
				result[entry.Schema+"."+entry.Name] = entry.DistByEnum
			}
		}
		return result
	}

	It("marks the entries of the tables found in the restore database, comparing unquoted names", func() {
		markTablesDistributedByEnum(dataEntries, map[uint32]RelationName{
			1: {Schema: "public", Name: "plain"},
			2: {Schema: "public", Name: "json"},
			3: {Schema: "Mixed Schema", Name: `Quoted "name"`},
		}, "")

		Expect(distByEnum()).To(Equal(map[string]bool{
			"public.plain":                     true,
			`public."json"`:                    true,
			`"Mixed Schema"."Quoted ""name"""`: true,
			"public.not_enum":                  false,
			"public.marked":                    true,
		}))
	})
	It("looks the tables up in the redirect schema", func() {
		markTablesDistributedByEnum(dataEntries, map[uint32]RelationName{
			1: {Schema: "public", Name: "plain"},
			2: {Schema: "Other Schema", Name: "not_enum"},
		}, "Other Schema")

		Expect(distByEnum()).To(Equal(map[string]bool{
			"public.plain":                     false,
			`public."json"`:                    false,
			`"Mixed Schema"."Quoted ""name"""`: false,
			"public.not_enum":                  true,
			"public.marked":                    true,
		}))
	})
	It("leaves the entries alone when no table is distributed by an enum", func() {
		markTablesDistributedByEnum(dataEntries, map[uint32]RelationName{}, "")

		Expect(distByEnum()).To(Equal(map[string]bool{
			"public.plain":                     false,
			`public."json"`:                    false,
			`"Mixed Schema"."Quoted ""name"""`: false,
			"public.not_enum":                  false,
			"public.marked":                    true,
		}))
	})
})
