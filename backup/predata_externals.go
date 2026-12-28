package backup

/*
 * This file contains structs and functions related to backing up metadata on the
 * coordinator for objects that connect to external data (external tables and external
 * protocols).
 */

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"github.com/greenplum-db/gpbackup/toc"
	"github.com/greenplum-db/gpbackup/utils"
	"github.com/warehouse-pg/common-go-libs/gplog"
)

const (
	// Type of external table
	READABLE = iota
	READABLE_WEB
	WRITABLE
	WRITABLE_WEB
	// Protocol external table is using
	FILE
	GPFDIST
	GPHDFS
	HTTP
	S3
)

type ExternalTableDefinition struct {
	Oid             uint32
	Type            int
	Protocol        int
	Location        sql.NullString
	ExecLocation    string
	FormatType      string
	FormatOpts      string
	Command         string
	RejectLimit     int
	RejectLimitType string
	ErrTableName    string
	ErrTableSchema  string
	LogErrors       bool
	LogErrPersist   bool
	Encoding        string
	Writable        bool
	URIs            []string
}

func PrintExternalTableCreateStatement(metadataFile *utils.FileWithByteCount, objToc *toc.TOC, table Table) {
	start := metadataFile.ByteCount
	tableTypeStrMap := map[int]string{
		READABLE:     "READABLE EXTERNAL",
		READABLE_WEB: "READABLE EXTERNAL WEB",
		WRITABLE:     "WRITABLE EXTERNAL",
		WRITABLE_WEB: "WRITABLE EXTERNAL WEB",
	}
	extTableDef := table.ExtTableDef
	extTableDef.Type, extTableDef.Protocol = DetermineExternalTableCharacteristics(extTableDef)
	metadataFile.MustPrintf("\n\nCREATE %s TABLE %s (\n", tableTypeStrMap[extTableDef.Type], table.FQN())
	printColumnDefinitions(metadataFile, table.ColumnDefs, "")
	metadataFile.MustPrintf(") ")
	PrintExternalTableStatements(metadataFile, table.FQN(), extTableDef)
	if extTableDef.Writable {
		metadataFile.MustPrintf("\n%s", table.DistPolicy.Policy)
	}
	metadataFile.MustPrintf(";")
	if objToc != nil {
		section, entry := table.GetMetadataEntry()
		tier := globalTierMap[table.GetUniqueID()]
		objToc.AddMetadataEntry(section, entry, start, metadataFile.ByteCount, tier)
	}
}

func DetermineExternalTableCharacteristics(extTableDef ExternalTableDefinition) (int, int) {
	isWritable := extTableDef.Writable
	var tableType int
	tableProtocol := -1
	if !extTableDef.Location.Valid ||
		extTableDef.Location.String == "" { // EXTERNAL WEB tables may have EXECUTE instead of LOCATION
		tableProtocol = HTTP
		if isWritable {
			tableType = WRITABLE_WEB
		} else {
			tableType = READABLE_WEB
		}
	} else {
		/*
		 * All data sources must use the same protocol, so we can use Location to determine
		 * the table's protocol even though it only holds one data source URI.
		 */
		isWeb := strings.HasPrefix(extTableDef.Location.String, "http")
		if isWeb && isWritable {
			tableType = WRITABLE_WEB
		} else if isWeb && !isWritable {
			tableType = READABLE_WEB
		} else if !isWeb && isWritable {
			tableType = WRITABLE
		} else {
			tableType = READABLE
		}
		prefix := extTableDef.Location.String[0:strings.Index(extTableDef.Location.String, "://")]
		switch prefix {
		case "file":
			tableProtocol = FILE
		case "gpfdist":
			tableProtocol = GPFDIST
		case "gpfdists":
			tableProtocol = GPFDIST
		case "gphdfs":
			tableProtocol = GPHDFS
		case "http":
			tableProtocol = HTTP
		case "https":
			tableProtocol = HTTP
		case "s3":
			tableProtocol = S3
		}
	}
	return tableType, tableProtocol
}

func generateExecuteStatement(extTableDef ExternalTableDefinition) string {
	var executeStatement string

	extTableDef.Command = strings.Replace(extTableDef.Command, `'`, `''`, -1)
	executeStatement += fmt.Sprintf("EXECUTE '%s'", extTableDef.Command)
	execType := strings.Split(extTableDef.ExecLocation, ":")
	switch execType[0] {
	case "ALL_SEGMENTS": // Default case, don't print anything else
	case "HOST":
		executeStatement += fmt.Sprintf(" ON HOST '%s'", utils.EscapeSingleQuotes(execType[1]))
	case "MASTER_ONLY":
		executeStatement += " ON MASTER"
	case "COORDINATOR_ONLY":
		executeStatement += " ON COORDINATOR"
	case "PER_HOST":
		executeStatement += " ON HOST"
	case "SEGMENT_ID":
		executeStatement += fmt.Sprintf(" ON SEGMENT %s", execType[1])
	case "TOTAL_SEGS":
		executeStatement += fmt.Sprintf(" ON %s", execType[1])
	}

	return executeStatement
}

// One option of an external table's FORMAT clause, as the server holds it.
type externalFormatOption struct {
	Name    string
	Value   string
	Columns []string // force_not_null and force_quote: unquoted column names, or "*"
}

/*
 * The format options of an external table, read from pg_exttable.fmtopts.
 * The server writes that text with each value between apostrophes and does
 * not escape it, so a value can contain an apostrophe followed by a space,
 * and the text cannot be split at the apostrophes.  It is read with the rules
 * the server itself uses to read it back (parseCopyFormatString() and
 * parseCustomFormatString() in fileam.c), which decide the values the
 * external table really has.  ok is false when the server could not read it
 * either.
 *
 * Only external tables of GPDB 5 and 6 come here: in GPDB 7+ an external
 * table is a foreign table and is written as one, with its options quoted
 * from pg_foreign_table.ftoptions.
 */
func getExternalFormatOptions(extTableDef ExternalTableDefinition) (options []externalFormatOption, ok bool) {
	scanner := &fmtoptsScanner{text: extTableDef.FormatOpts}
	if extTableDef.FormatType == "t" || extTableDef.FormatType == "c" {
		return scanner.parseCopyFormatOptions()
	}
	return scanner.parseCustomFormatOptions()
}

/*
 * Reads pg_exttable.fmtopts token by token, as strtokx2() in fileam.c does
 * with the whitespace " \t\n\r" and no escape character.
 */
type fmtoptsScanner struct {
	text string
	pos  int
}

func (s *fmtoptsScanner) skipWhitespace() {
	for s.pos < len(s.text) && strings.IndexByte(" \t\n\r", s.text[s.pos]) >= 0 {
		s.pos++
	}
}

/*
 * Returns the next token as it appears in the text, quotes included, or ""
 * at the end.  A character in delim is a token of its own; a token that
 * starts with the quote character runs to the matching quote, where a
 * doubled quote stands for one.
 */
func (s *fmtoptsScanner) next(delim string, quote byte) string {
	s.skipWhitespace()
	if s.pos == len(s.text) {
		return ""
	}
	start := s.pos
	if strings.IndexByte(delim, s.text[s.pos]) >= 0 {
		s.pos++
		return s.text[start:s.pos]
	}
	if quote != 0 && s.text[s.pos] == quote {
		p := s.pos + 1
		/*
		 * strtokx2() reads a value of a single quote character, which the
		 * server stores as ''' rather than '''', as one quote.
		 */
		if len(s.text)-p >= 3 && s.text[p] == quote && s.text[p+1] == quote && s.text[p+2] != quote {
			p++
		}
		for p < len(s.text) {
			if s.text[p] == quote && p+1 < len(s.text) && s.text[p+1] == quote {
				p += 2
			} else if s.text[p] == quote {
				p++
				break
			} else {
				p++
			}
		}
		s.pos = p
		return s.text[start:s.pos]
	}
	stopAt := " \t\n\r" + delim
	if quote != 0 {
		stopAt += string(quote)
	}
	for s.pos < len(s.text) && strings.IndexByte(stopAt, s.text[s.pos]) < 0 {
		s.pos++
	}
	return s.text[start:s.pos]
}

/*
 * Returns the next value, which strtokx2() reads with the apostrophe as quote
 * character and strip_quotes() then unquotes.  ok is false at the end, and
 * for an E'' string, which the server never writes there.
 */
func (s *fmtoptsScanner) nextValue() (value string, ok bool) {
	token := s.next("", '\'')
	if token == "" || ((token[0] == 'E' || token[0] == 'e') && len(token) > 1 && token[1] == '\'') {
		return "", false
	}
	return stripQuotes(token, '\''), true
}

// Port of strip_quotes() in fileam.c, with no escape character.
func stripQuotes(token string, quote byte) string {
	var result strings.Builder
	i := 0
	if i < len(token) && token[i] == quote {
		i++
	}
	for i < len(token) {
		if token[i] == quote && i+1 == len(token) {
			break
		}
		if token[i] == quote && token[i+1] == quote {
			i++
		}
		result.WriteByte(token[i])
		i++
	}
	return result.String()
}

/*
 * Reads a FORCE NOT NULL or FORCE QUOTE column list.  The server writes each
 * column with quote_identifier(); a quoted one is unquoted here and quoted
 * again on output, and any other token is taken as a column name as it is.
 * Returns the token that follows the list, which is the next keyword.
 */
func (s *fmtoptsScanner) nextColumns(allowStar bool) (columns []string, following string, ok bool) {
	columns = make([]string, 0)
	for {
		token := s.next(",", '"')
		if token == "" || token == "," {
			return nil, "", false
		}
		if allowStar && token == "*" {
			return []string{"*"}, s.next(",", '"'), true
		}
		if len(token) >= 2 && token[0] == '"' && token[len(token)-1] == '"' {
			token = strings.ReplaceAll(token[1:len(token)-1], `""`, `"`)
		}
		columns = append(columns, token)
		following = s.next(",", '"')
		if following != "," {
			return columns, following, true
		}
	}
}

// Port of parseCopyFormatString() in fileam.c.
func (s *fmtoptsScanner) parseCopyFormatOptions() (options []externalFormatOption, ok bool) {
	options = make([]externalFormatOption, 0)
	token := s.next("", 0)
	for token != "" {
		fetchNext := true
		switch strings.ToLower(token) {
		case "header":
			options = append(options, externalFormatOption{Name: "header"})
		case "delimiter", "null", "quote", "escape", "newline":
			value, ok := s.nextValue()
			if !ok {
				return nil, false
			}
			options = append(options, externalFormatOption{Name: strings.ToLower(token), Value: value})
		case "force":
			var name string
			switch strings.ToLower(s.next(",", '"')) {
			case "not":
				if strings.ToLower(s.next(",", '"')) != "null" {
					return nil, false
				}
				name = "force_not_null"
			case "quote":
				name = "force_quote"
			default:
				return nil, false
			}
			columns, following, ok := s.nextColumns(name == "force_quote")
			if !ok {
				return nil, false
			}
			options = append(options, externalFormatOption{Name: name, Columns: columns})
			token = following
			fetchNext = false
		case "fill":
			if strings.ToLower(s.next(",", '"')) != "missing" || strings.ToLower(s.next(",", '"')) != "fields" {
				return nil, false
			}
			options = append(options, externalFormatOption{Name: "fill_missing_fields"})
		default:
			return nil, false
		}
		if fetchNext {
			token = s.next("", 0)
		}
	}
	return options, true
}

// Port of parseCustomFormatString() in fileam.c.
func (s *fmtoptsScanner) parseCustomFormatOptions() (options []externalFormatOption, ok bool) {
	options = make([]externalFormatOption, 0)
	for key := s.next("", 0); key != ""; key = s.next("", 0) {
		value, ok := s.nextValue()
		if !ok {
			return nil, false
		}
		// The server stores a space in a key as <gpx20> (MPP-14467)
		options = append(options, externalFormatOption{Name: strings.ReplaceAll(key, "<gpx20>", " "), Value: value})
	}
	return options, true
}

// Every value is written as an E” string, so it reads the same whatever standard_conforming_strings is.
func formatOptionValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `\'`)
	return "E'" + value + "'"
}

var plainIdentifierPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func formatOptionIdentifier(name string) string {
	if plainIdentifierPattern.MatchString(name) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func formatOptionColumns(columns []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		if column == "*" && len(columns) == 1 {
			quoted[i] = column
		} else {
			quoted[i] = formatOptionIdentifier(column)
		}
	}
	return strings.Join(quoted, ",")
}

/*
 * TEXT and CSV take their options in the external table syntax, such as
 * "delimiter E'|' fill missing fields".  CUSTOM, AVRO and PARQUET take
 * "name = value" pairs.
 */
func formatOptionsClause(formatType string, options []externalFormatOption) string {
	clauses := make([]string, 0, len(options))
	for _, option := range options {
		if formatType == "TEXT" || formatType == "CSV" {
			switch option.Name {
			case "header":
				clauses = append(clauses, "header")
			case "fill_missing_fields":
				clauses = append(clauses, "fill missing fields")
			case "force_not_null":
				clauses = append(clauses, "force not null "+formatOptionColumns(option.Columns))
			case "force_quote":
				clauses = append(clauses, "force quote "+formatOptionColumns(option.Columns))
			default:
				clauses = append(clauses, formatOptionIdentifier(option.Name)+" "+formatOptionValue(option.Value))
			}
		} else {
			clauses = append(clauses, formatOptionIdentifier(option.Name)+" = "+formatOptionValue(option.Value))
		}
	}
	if formatType == "TEXT" || formatType == "CSV" {
		return strings.Join(clauses, " ")
	}
	return strings.Join(clauses, ", ")
}

func GenerateFormatStatement(extTableDef ExternalTableDefinition) string {
	var formatStatement string
	formatType := ""
	switch extTableDef.FormatType {
	case "t":
		formatType = "TEXT"
	case "c":
		formatType = "CSV"
	case "b":
		formatType = "CUSTOM"
	case "a":
		formatType = "AVRO"
	case "p":
		formatType = "PARQUET"
	}
	formatStatement += fmt.Sprintf("FORMAT '%s'", formatType)

	options, ok := getExternalFormatOptions(extTableDef)
	if !ok {
		gplog.Warn("The format options %q of an external table cannot be read, by the server either; the table is backed up with the default options of its format.", extTableDef.FormatOpts)
		return formatStatement
	}
	if len(options) > 0 {
		formatStatement += fmt.Sprintf(" (%s)", formatOptionsClause(formatType, options))
	}

	return formatStatement
}

func generateLogErrorStatement(extTableDef ExternalTableDefinition) string {
	logErrorStatement := ""
	if extTableDef.LogErrors {
		if extTableDef.LogErrPersist {
			logErrorStatement += "\nLOG ERRORS PERSISTENTLY"
		} else {
			logErrorStatement += "\nLOG ERRORS"
		}
	} else if extTableDef.ErrTableName != "" && extTableDef.ErrTableSchema != "" {
		errTableFQN := utils.MakeFQN(extTableDef.ErrTableSchema, extTableDef.ErrTableName)
		logErrorStatement += fmt.Sprintf("\nLOG ERRORS INTO %s", errTableFQN)
	}
	if extTableDef.RejectLimit != 0 {
		logErrorStatement += fmt.Sprintf("\nSEGMENT REJECT LIMIT %d ", extTableDef.RejectLimit)
		switch extTableDef.RejectLimitType {
		case "r":
			logErrorStatement += "ROWS"
		case "p":
			logErrorStatement += "PERCENT"
		}
	}

	return logErrorStatement
}

func PrintExternalTableStatements(metadataFile *utils.FileWithByteCount, tableName string, extTableDef ExternalTableDefinition) {
	if extTableDef.Type != WRITABLE_WEB {
		if len(extTableDef.URIs) > 0 {
			uris := make([]string, len(extTableDef.URIs))
			for i, uri := range extTableDef.URIs {
				uris[i] = utils.EscapeSingleQuotes(uri)
			}
			metadataFile.MustPrintf("LOCATION (\n\t'%s'\n)", strings.Join(uris, "',\n\t'"))
		}
	}
	if extTableDef.Type == READABLE || (extTableDef.Type == WRITABLE_WEB && extTableDef.Protocol == S3) {
		if extTableDef.ExecLocation == "COORDINATOR_ONLY" {
			metadataFile.MustPrintf(" ON COORDINATOR")
		} else if extTableDef.ExecLocation == "COORDINATOR_ONLY" {
			metadataFile.MustPrintf(" ON COORDINATOR")
		}
	}
	if extTableDef.Type == READABLE_WEB || extTableDef.Type == WRITABLE_WEB {
		if extTableDef.Command != "" {
			metadataFile.MustPrint(generateExecuteStatement(extTableDef))
		}
	}
	metadataFile.MustPrintln()
	metadataFile.MustPrint(GenerateFormatStatement(extTableDef))
	metadataFile.MustPrintln()
	metadataFile.MustPrintf("ENCODING '%s'", extTableDef.Encoding)
	if extTableDef.Type == READABLE || extTableDef.Type == READABLE_WEB {
		metadataFile.MustPrint(generateLogErrorStatement(extTableDef))
	}
}

func PrintCreateExternalProtocolStatement(metadataFile *utils.FileWithByteCount, objToc *toc.TOC, protocol ExternalProtocol, funcInfoMap map[uint32]FunctionInfo, protoMetadata ObjectMetadata) {
	start := metadataFile.ByteCount
	funcOidList := []uint32{protocol.ReadFunction, protocol.WriteFunction, protocol.Validator}
	hasUserDefinedFunc := false
	tier := globalTierMap[protocol.GetUniqueID()]
	for _, funcOid := range funcOidList {
		if funcInfo, ok := funcInfoMap[funcOid]; ok && !funcInfo.IsInternal {
			hasUserDefinedFunc = true
		}
	}
	if hasUserDefinedFunc {
		protocolFunctions := make([]string, 0)
		if protocol.ReadFunction != 0 {
			protocolFunctions = append(protocolFunctions, fmt.Sprintf("readfunc = %s", funcInfoMap[protocol.ReadFunction].QualifiedName))
		}
		if protocol.WriteFunction != 0 {
			protocolFunctions = append(protocolFunctions, fmt.Sprintf("writefunc = %s", funcInfoMap[protocol.WriteFunction].QualifiedName))
		}
		if protocol.Validator != 0 {
			protocolFunctions = append(protocolFunctions, fmt.Sprintf("validatorfunc = %s", funcInfoMap[protocol.Validator].QualifiedName))
		}

		metadataFile.MustPrintf("\n\nCREATE ")
		if protocol.Trusted {
			metadataFile.MustPrintf("TRUSTED ")
		}
		metadataFile.MustPrintf("PROTOCOL %s (%s);\n", protocol.Name, strings.Join(protocolFunctions, ", "))

		section, entry := protocol.GetMetadataEntry()
		objToc.AddMetadataEntry(section, entry, start, metadataFile.ByteCount, tier)
	}
	PrintObjectMetadata(metadataFile, objToc, protoMetadata, protocol, "", tier)
}

func PrintExchangeExternalPartitionStatements(metadataFile *utils.FileWithByteCount, objToc *toc.TOC, extPartitions []PartitionInfo, partInfoMap map[uint32]PartitionInfo, tables []Table) {
	tableNameMap := make(map[uint32]string, len(tables))
	for _, table := range tables {
		tableNameMap[table.Oid] = table.FQN()
	}
	for _, externalPartition := range extPartitions {
		extPartRelationName := tableNameMap[externalPartition.RelationOid]
		if extPartRelationName == "" {
			continue // Not included in the list of tables to back up
		}
		parentRelationName := utils.MakeFQN(externalPartition.ParentSchema, externalPartition.ParentRelationName)
		start := metadataFile.ByteCount
		alterPartitionStr := ""
		maxParentTier := []uint32{0, 0}
		currentPartition := externalPartition
		for currentPartition.PartitionParentRuleOid != 0 {
			parent := partInfoMap[currentPartition.PartitionParentRuleOid]
			if parent.PartitionName == "" {
				alterPartitionStr = fmt.Sprintf("ALTER PARTITION FOR (RANK(%d)) ", parent.PartitionRank) + alterPartitionStr
			} else {
				// Keep track of deepest tier for partition parents, to ensure that the exchange
				// statement is always run after the parent exists
				parentTier, ok := globalTierMap[UniqueID{ClassID: PG_CLASS_OID, Oid: parent.RelationOid}]
				if ok && parentTier[0] > maxParentTier[0] {
					maxParentTier = parentTier
				}

				alterPartitionStr = fmt.Sprintf("ALTER PARTITION %s ", parent.PartitionName) + alterPartitionStr
			}
			currentPartition = parent
		}
		metadataFile.MustPrintf("\n\nALTER TABLE %s %s", parentRelationName, alterPartitionStr)
		if externalPartition.PartitionName == "" {
			metadataFile.MustPrintf("EXCHANGE PARTITION FOR (RANK(%d)) ", externalPartition.PartitionRank)
		} else {
			metadataFile.MustPrintf("EXCHANGE PARTITION %s ", externalPartition.PartitionName)
		}
		metadataFile.MustPrintf("WITH TABLE %s WITHOUT VALIDATION;", extPartRelationName)
		metadataFile.MustPrintf("\n\nDROP TABLE %s;", extPartRelationName)

		section, entry := externalPartition.GetMetadataEntry()
		objToc.AddMetadataEntry(section, entry, start, metadataFile.ByteCount, []uint32{maxParentTier[0] + 1, maxParentTier[1]})
	}
}
