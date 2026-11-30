package integration

import (
	"github.com/greenplum-db/gpbackup/backup"
	"github.com/greenplum-db/gpbackup/restore"
	"github.com/greenplum-db/gpbackup/testutils"
	"github.com/warehouse-pg/common-go-libs/testhelper"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("restore integration tests", func() {
	Describe("GetTablesDistributedByEnum", func() {
		oid := func(name string) uint32 {
			return testutils.OidFromObjectName(connectionPool, "public", name, backup.TYPE_RELATION)
		}
		It("returns the tables whose distribution key has a column of an enum or of an array, range or domain of one", func() {
			testutils.SkipIfBefore6(connectionPool)
			testhelper.AssertQueryRuns(connectionPool, `
				CREATE TYPE public.dist_enum AS ENUM ('a', 'b', 'c');
				CREATE TYPE public.dist_enum_range AS RANGE (subtype = public.dist_enum);
				CREATE DOMAIN public.dist_enum_domain AS public.dist_enum;
				CREATE DOMAIN public.dist_enum_array_domain AS public.dist_enum[];
				CREATE TABLE public.dist_enum_plain(i int, k public.dist_enum) DISTRIBUTED BY (i, k);
				CREATE TABLE public.dist_enum_array(k public.dist_enum[], i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_enum_rng(k public.dist_enum_range, i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_enum_dom(k public.dist_enum_domain, i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_enum_array_dom(i int, k public.dist_enum_array_domain) DISTRIBUTED BY (i, k);
				CREATE TABLE public."Dist enum quoted"(k public.dist_enum) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_text_array(k text[], e public.dist_enum) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_random_enum(e public.dist_enum) DISTRIBUTED RANDOMLY;`)
			defer testhelper.AssertQueryRuns(connectionPool, `
				DROP TABLE public.dist_enum_plain, public.dist_enum_array, public.dist_enum_rng, public.dist_enum_dom,
					public.dist_enum_array_dom, public."Dist enum quoted", public.dist_text_array, public.dist_random_enum;
				DROP DOMAIN public.dist_enum_array_domain;
				DROP DOMAIN public.dist_enum_domain;
				DROP TYPE public.dist_enum_range;
				DROP TYPE public.dist_enum;`)

			enumTables := restore.GetTablesDistributedByEnum(connectionPool)

			for _, name := range []string{"dist_enum_plain", "dist_enum_array", "dist_enum_rng", "dist_enum_dom", "dist_enum_array_dom", "Dist enum quoted"} {
				Expect(enumTables).To(HaveKeyWithValue(oid(name), restore.RelationName{Schema: "public", Name: name}))
			}
			Expect(enumTables).ToNot(HaveKey(oid("dist_text_array")))
			Expect(enumTables).ToNot(HaveKey(oid("dist_random_enum")))
		})
		It("returns the tables whose distribution key has a column of a multirange or a composite type containing an enum", func() {
			if connectionPool.Version.Before("19") {
				Skip("Test only applicable to WHPG 19 and above")
			}
			testhelper.AssertQueryRuns(connectionPool, `
				CREATE TYPE public.dist_enum AS ENUM ('a', 'b', 'c');
				CREATE TYPE public.dist_enum_range AS RANGE (subtype = public.dist_enum, multirange_type_name = public.dist_enum_multirange);
				CREATE TYPE public.dist_enum_comp AS (x public.dist_enum, y int);
				CREATE TYPE public.dist_enum_nested_comp AS (c public.dist_enum_comp[], z int);
				CREATE TYPE public.dist_int_comp AS (x int, y text[]);
				CREATE DOMAIN public.dist_enum_comp_domain AS public.dist_enum_comp;
				CREATE TABLE public.dist_enum_mr(k public.dist_enum_multirange, i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_enum_comp_key(k public.dist_enum_comp, i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_enum_comp_array(k public.dist_enum_comp[], i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_enum_nested(k public.dist_enum_nested_comp, i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_enum_comp_dom(k public.dist_enum_comp_domain, i int) DISTRIBUTED BY (k);
				CREATE TABLE public.dist_int_comp_key(k public.dist_int_comp, e public.dist_enum) DISTRIBUTED BY (k);`)
			defer testhelper.AssertQueryRuns(connectionPool, `
				DROP TABLE public.dist_enum_mr, public.dist_enum_comp_key, public.dist_enum_comp_array, public.dist_enum_nested,
					public.dist_enum_comp_dom, public.dist_int_comp_key;
				DROP DOMAIN public.dist_enum_comp_domain;
				DROP TYPE public.dist_int_comp;
				DROP TYPE public.dist_enum_nested_comp;
				DROP TYPE public.dist_enum_comp;
				DROP TYPE public.dist_enum_range;
				DROP TYPE public.dist_enum;`)

			enumTables := restore.GetTablesDistributedByEnum(connectionPool)

			for _, name := range []string{"dist_enum_mr", "dist_enum_comp_key", "dist_enum_comp_array", "dist_enum_nested", "dist_enum_comp_dom"} {
				Expect(enumTables).To(HaveKeyWithValue(oid(name), restore.RelationName{Schema: "public", Name: name}))
			}
			Expect(enumTables).ToNot(HaveKey(oid("dist_int_comp_key")))
		})
	})
})
