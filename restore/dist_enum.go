package restore

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/greenplum-db/gpbackup/toc"
	"github.com/greenplum-db/gpbackup/utils"
	"github.com/warehouse-pg/common-go-libs/dbconn"
	"github.com/warehouse-pg/common-go-libs/gplog"
)

// RelationName is the unquoted schema and name of a relation, as they are
// stored in the catalog.
type RelationName struct {
	Schema string
	Name   string
}

/*
 * An enum value hashes by the OID of its label, and a type built from other
 * types hashes the values of those with their own hash: an array its elements,
 * a range its bounds, a multirange its ranges and a composite type its fields.
 * A domain hashes like its base type. So a distribution key column whose type
 * is an enum, or contains one through any chain of these, hashes differently
 * in a database where the enum was created anew. A table with such a column
 * in its distribution key has to be redistributed after its data is restored.
 *
 * GetTablesDistributedByEnum returns these tables of the given database, keyed
 * by OID. gprestore asks the restore database, where the tables exist before
 * their data is loaded, rather than relying on what the backup recorded.
 * Distribution keys with column types only exist from GPDB 6 on; before that
 * it returns an empty map.
 */
func GetTablesDistributedByEnum(connectionPool *dbconn.DBConn) map[uint32]RelationName {
	tables := make(map[uint32]RelationName)
	if connectionPool.Version.Before("6") {
		return tables
	}

	enumDependent := getEnumDependentTypes(connectionPool)
	if len(enumDependent) == 0 {
		return tables
	}

	typeOids := make([]string, 0, len(enumDependent))
	for oid := range enumDependent {
		typeOids = append(typeOids, strconv.FormatUint(uint64(oid), 10))
	}
	keyQuery := fmt.Sprintf(`
	SELECT DISTINCT d.localoid AS oid, n.nspname AS schema, c.relname AS name
	FROM pg_catalog.gp_distribution_policy d
		JOIN pg_catalog.pg_class c ON c.oid = d.localoid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_attribute a ON a.attrelid = d.localoid
			AND a.attnum = ANY (d.distkey::pg_catalog.int2[])
	WHERE a.atttypid = ANY ('{%s}'::pg_catalog.oid[])`, strings.Join(typeOids, ","))
	results := make([]struct {
		Oid    uint32
		Schema string
		Name   string
	}, 0)
	err := connectionPool.Select(&results, keyQuery)
	gplog.FatalOnError(err)

	for _, result := range results {
		tables[result.Oid] = RelationName{Schema: result.Schema, Name: result.Name}
	}
	return tables
}

/*
 * getEnumDependentTypes returns the enums of the database and every type that
 * contains one. The query lists, for each type that could contain an enum, the
 * types it is built from directly; the closure is computed here. Types that
 * cannot contain an enum, such as base types and arrays of them, are left out
 * to keep the list short.
 *
 * Composite types and multiranges can be hashed for distribution from WHPG 19
 * on. Every table has a composite row type, so only fields whose type could
 * itself contain an enum are listed.
 */
func getEnumDependentTypes(connectionPool *dbconn.DBConn) map[uint32]bool {
	containerKinds := `'e', 'd', 'r'`
	extraEdges := ""
	if connectionPool.Version.AtLeast("19") {
		containerKinds = `'e', 'd', 'r', 'm', 'c'`
		extraEdges = `
	UNION ALL
	SELECT r.rngmultitypid, r.rngtypid
	FROM pg_catalog.pg_range r
	WHERE r.rngtypid IN (SELECT oid FROM candidates)
	UNION ALL
	SELECT t.oid, a.atttypid
	FROM candidates t
		JOIN pg_catalog.pg_attribute a ON a.attrelid = t.typrelid
			AND a.attnum > 0 AND NOT a.attisdropped
	WHERE t.typtype = 'c' AND a.atttypid IN (SELECT oid FROM candidates)`
	}
	typeQuery := fmt.Sprintf(`
	WITH candidates AS (
		SELECT t.oid, t.typtype, t.typbasetype, t.typelem, t.typrelid
		FROM pg_catalog.pg_type t
			LEFT JOIN pg_catalog.pg_type e ON e.oid = t.typelem
		WHERE t.typtype IN (%[1]s) OR e.typtype IN (%[1]s)
	)
	SELECT oid, 0 AS dependency
	FROM candidates
	WHERE typtype = 'e'
	UNION ALL
	SELECT oid, typbasetype
	FROM candidates
	WHERE typtype = 'd' AND typbasetype IN (SELECT oid FROM candidates)
	UNION ALL
	SELECT oid, typelem
	FROM candidates
	WHERE typelem IN (SELECT oid FROM candidates)
	UNION ALL
	SELECT r.rngtypid, r.rngsubtype
	FROM pg_catalog.pg_range r
	WHERE r.rngsubtype IN (SELECT oid FROM candidates)%[2]s`, containerKinds, extraEdges)
	edges := make([]struct {
		Oid        uint32
		Dependency uint32
	}, 0)
	err := connectionPool.Select(&edges, typeQuery)
	gplog.FatalOnError(err)

	enumDependent := make(map[uint32]bool)
	for _, edge := range edges {
		if edge.Dependency == 0 {
			enumDependent[edge.Oid] = true
		}
	}
	for changed := len(enumDependent) > 0; changed; {
		changed = false
		for _, edge := range edges {
			if !enumDependent[edge.Oid] && enumDependent[edge.Dependency] {
				enumDependent[edge.Oid] = true
				changed = true
			}
		}
	}
	return enumDependent
}

/*
 * markTablesDistributedByEnum sets DistByEnum on the data entries of the given
 * tables, which GetTablesDistributedByEnum found in the restore database.
 *
 * The TOC records whether a table is distributed by an enum, but only for a
 * key column of an enum type itself, and older backups missed some keys of an
 * enum and another column. The restore database covers every type that
 * contains an enum, and backups taken by any version. A backup is never
 * restored by a gprestore older than the gpbackup that took it, so gpbackup
 * need not record more.
 *
 * The TOC holds names quoted by the backup database, whose quoting rules can
 * differ from the restore database's, so names are compared unquoted.
 * redirectSchema is the unquoted name of the schema the tables are restored
 * into, if any.
 */
func markTablesDistributedByEnum(dataEntries map[string][]toc.CoordinatorDataEntry, enumTables map[uint32]RelationName, redirectSchema string) {
	if len(enumTables) == 0 {
		return
	}
	isEnumTable := make(map[RelationName]bool, len(enumTables))
	for _, table := range enumTables {
		isEnumTable[table] = true
	}
	for _, entries := range dataEntries {
		for i := range entries {
			if entries[i].DistByEnum {
				continue
			}
			table := RelationName{Schema: utils.UnquoteIdent(entries[i].Schema), Name: utils.UnquoteIdent(entries[i].Name)}
			if redirectSchema != "" {
				table.Schema = redirectSchema
			}
			if isEnumTable[table] {
				gplog.Verbose("Table %s.%s is distributed by an enum; its data will be redistributed after it is restored", entries[i].Schema, entries[i].Name)
				entries[i].DistByEnum = true
			}
		}
	}
}
