package mysql

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/pkg/errors"

	"github.com/bytebase/omni/mysql/catalog"

	storepb "github.com/bytebase/bytebase/backend/generated-go/store"
	"github.com/bytebase/bytebase/backend/plugin/advisor/code"
	"github.com/bytebase/bytebase/backend/plugin/schema"
	"github.com/bytebase/bytebase/backend/plugin/schema/internal/omnicatalog"
	"github.com/bytebase/bytebase/backend/store/model"
)

func init() {
	// MySQL-only for now: OceanBase is intentionally NOT registered pending validation
	// against a live OceanBase oracle — an executable-but-unvalidated registration would
	// route OB declarative releases through untested diff/drop-advice paths.
	schema.RegisterDiffSDLMigration(storepb.Engine_MYSQL, mysqlDiffSDLMigrationWithContext)
	schema.RegisterSDLDropAdvices(storepb.Engine_MYSQL, mysqlSDLDropAdvices)
	// Metadata-to-metadata diffs (DatabaseService.DiffMetadata, changelog-target
	// DiffSchema) load the snapshots into omni's catalog rather than round-tripping
	// them through SDL text, so one object omni cannot parse does not fail the diff.
	schema.RegisterDiffMetadataMigration(storepb.Engine_MYSQL, omniDiffMetadataMigration)
}

// sdlDatabaseContext is the synthetic database both SDL inputs are loaded under,
// the same one the metadata diff loads both snapshots under.
// Bytebase declarative schema text is single-database and unqualified (no leading
// CREATE DATABASE / USE), but the omni catalog resolves unqualified CREATE TABLE,
// foreign-key, and view references against a current database and errors with
// "No database selected" otherwise. Loading both the source (dumped) and target
// (user) SDL under the SAME fixed database name keeps every table identity key
// (database, name) aligned, so the database wrapper is invisible to the diff.
const sdlDatabaseContext = omnicatalog.Database

// withDatabaseContext prepends a CREATE DATABASE / USE preamble so unqualified
// declarative DDL resolves. foreign_key_checks is left to LoadSDL, which disables
// it for the whole load.
func withDatabaseContext(text string) string {
	return "CREATE DATABASE IF NOT EXISTS `" + sdlDatabaseContext + "`;\nUSE `" + sdlDatabaseContext + "`;\n" + text
}

// prologueLineCount is the number of lines withDatabaseContext prepends. Omni reports
// parse positions against the wrapped text; errors surfaced to callers must subtract
// the prologue so "(line N, column M)" points into the caller's schema text (the
// user's SDL file), not the synthetic bbcatalog preamble.
const prologueLineCount = 2

var errorLinePattern = regexp.MustCompile(`\(line (\d+), column (\d+)\)`)

// adjustPrologueError rewrites omni parse positions in err's message from
// wrapped-text coordinates to caller-text coordinates. Positions inside the
// prologue itself (line <= prologueLineCount) are left untouched — they cannot
// originate from caller text and losing them would hide an internal bug.
func adjustPrologueError(err error) error {
	if err == nil {
		return nil
	}
	msg := errorLinePattern.ReplaceAllStringFunc(err.Error(), func(m string) string {
		sub := errorLinePattern.FindStringSubmatch(m)
		line, convErr := strconv.Atoi(sub[1])
		if convErr != nil || line <= prologueLineCount {
			return m
		}
		return fmt.Sprintf("(line %d, column %s)", line-prologueLineCount, sub[2])
	})
	return errors.New(msg)
}

// toCatalogSessionContextMap converts the engine-neutral schema.SDLSessionContextMap
// (built by the generic SDL layer from synced metadata) into omni's
// catalog.SessionContextMap. The two are field-for-field identical; this keeps the omni
// dependency confined to the MySQL package.
func toCatalogSessionContextMap(m *schema.SDLSessionContextMap) catalog.SessionContextMap {
	conv := func(src map[string]schema.SDLSessionContext) map[string]catalog.SessionContext {
		if len(src) == 0 {
			return nil
		}
		dst := make(map[string]catalog.SessionContext, len(src))
		for name, c := range src {
			dst[name] = catalog.SessionContext{
				SQLMode:             c.SQLMode,
				CharacterSetClient:  c.CharacterSetClient,
				CollationConnection: c.CollationConnection,
				TimeZone:            c.TimeZone,
			}
		}
		return dst
	}
	return catalog.SessionContextMap{
		Functions:  conv(m.Functions),
		Procedures: conv(m.Procedures),
		Triggers:   conv(m.Triggers),
		Events:     conv(m.Events),
	}
}

// mysqlDiffSDLMigrationWithContext is the registered SDL diff entry point: two schema
// texts plus the target server version in, migration SQL out. engineVersion is the synced
// database's version string (e.g. "5.7.25"), threaded by the release/DiffSchema paths
// so the omni catalog selects the version-correct normalizer (a 5.7 database is
// canonicalized as 5.7 — utf8mb4_general_ci default, integer display widths — instead
// of the 8.0 stored form); an empty or unparseable value falls back to 8.0.
//
// sessionCtx carries the source schema's per-object session context so a routine/trigger/
// event recreate is re-emitted under its ORIGINAL sql_mode/charset/collation (event
// time_zone too). It is nil for the SDL↔SDL and metadata↔metadata callers that have no
// synced metadata to source it from; only the live rollout (schema.SDLMigration) supplies
// it.
func mysqlDiffSDLMigrationWithContext(sourceSDL, targetSDL, engineVersion string, sessionCtx *schema.SDLSessionContextMap) (string, error) {
	plan, err := buildMigrationPlanWithVersion(sourceSDL, targetSDL, mysqlVersionFor(engineVersion), sessionCtx) // HACK(57)
	if err != nil {
		return "", err
	}
	if plan == nil {
		return "", nil
	}
	return omnicatalog.StripDatabaseContext(plan.SQL()), nil
}

// mysqlDiffSDLMigration is the bare (no session context) 3-arg form: two schema texts plus
// the target version, migration SQL out. It is the in-package convenience used by the SDL
// test suites — a recreate through it carries no session framing, matching the old
// behavior. Production callers reach the context-aware form via schema.SDLMigration.
func mysqlDiffSDLMigration(sourceSDL, targetSDL, engineVersion string) (string, error) {
	return mysqlDiffSDLMigrationWithContext(sourceSDL, targetSDL, engineVersion, nil)
}

// mysqlSDLDropAdvices analyzes the version-aware SDL migration plan from the current
// (dumped) schema to the user SDL and emits a WARNING advice for each destructive or
// in-place-replace operation, mirroring pg/sdl_migration.go's pgSDLDropAdvices.
// engineVersion is threaded so the plan is built against the version-correct stored form
// (a 5.7 schema is not phantom-diffed by the utf8mb4 default-collation gap), keeping the
// drop set free of false positives.
func mysqlSDLDropAdvices(userSDLText string, currentSchema *model.DatabaseMetadata, engineVersion string) ([]*storepb.Advice, error) {
	plan, err := sdlDropAdvicesPlan(userSDLText, currentSchema, engineVersion) // HACK(57)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, nil
	}

	// Classify view / function / procedure / trigger / event operations as DROP vs REPLACE.
	//
	// This omni build renders a redefinition two different ways depending on object kind:
	//   - view & event: a SINGLE OpCreate<Obj> carrying CREATE OR REPLACE / ALTER SQL (no
	//     paired drop);
	//   - function, procedure & trigger: a paired OpDrop<Obj> + OpCreate<Obj> of the same name.
	// A first-time create is always a lone OpCreate<Obj>, and a removal is always a lone
	// OpDrop<Obj>. The op-type alone therefore cannot tell a redefine from a first-time create,
	// so we cross-reference the per-kind drop/create name sets (for the paired case) and the
	// current schema (for the lone-create redefine case).
	//
	// Rules, keyed by the CREATE op-type:
	//   - drop AND create of a name both present  -> REPLACE, emitted once from the create
	//     (the paired drop is suppressed);
	//   - lone create of a name that already exists in currentSchema -> REPLACE (view/event
	//     redefine);
	//   - lone create of a name absent from currentSchema -> first-time create, no advice;
	//   - lone drop (no matching create) -> DROP.
	dropped := newNameSet()
	created := newNameSet()
	for _, op := range plan.Ops {
		if ct, ok := dropOpToCreateOp(op.Type); ok {
			dropped.add(ct, op.ObjectName)
		}
		if isCreateOp(op.Type) {
			created.add(op.Type, op.ObjectName)
		}
	}

	var advices []*storepb.Advice
	add := func(a *storepb.Advice) { advices = append(advices, a) }
	for _, op := range plan.Ops {
		switch op.Type {
		case catalog.OpDropTable:
			add(dropAdvice(fmt.Sprintf("Dropping table '%s' will result in data loss.", op.ObjectName)))
		// For column/index/constraint/foreign-key/check ops the omni MigrationOp carries the
		// owning TABLE name in both ObjectName and ParentObject; the precise sub-object name
		// lives only in op.SQL (e.g. "... DROP COLUMN `bio`"). So these advices name the table
		// and append the operation statement (with the synthetic bbcatalog qualifier stripped)
		// rather than a (table-valued) ObjectName.
		case catalog.OpDropColumn:
			add(dropAdvice(fmt.Sprintf("Dropping a column from table '%s' will result in data loss. (%s)", op.ParentObject, omnicatalog.StripDatabaseContext(op.SQL))))
		case catalog.OpModifyColumn:
			add(dropAdvice(fmt.Sprintf("Modifying a column on table '%s' may result in data loss. (%s)", op.ParentObject, omnicatalog.StripDatabaseContext(op.SQL))))
		case catalog.OpDropIndex:
			add(dropAdvice(fmt.Sprintf("Dropping an index on table '%s'. (%s)", op.ParentObject, omnicatalog.StripDatabaseContext(op.SQL))))
		case catalog.OpDropConstraint:
			add(dropAdvice(fmt.Sprintf("Dropping a constraint on table '%s'. (%s)", op.ParentObject, omnicatalog.StripDatabaseContext(op.SQL))))
		case catalog.OpDropForeignKey:
			add(dropAdvice(fmt.Sprintf("Dropping a foreign key on table '%s'. (%s)", op.ParentObject, omnicatalog.StripDatabaseContext(op.SQL))))
		case catalog.OpDropCheck:
			add(dropAdvice(fmt.Sprintf("Dropping a check constraint on table '%s'. (%s)", op.ParentObject, omnicatalog.StripDatabaseContext(op.SQL))))

		// Object DROP branches: warn unless this drop is the paired half of a redefinition
		// (the create half emits the single REPLACE advice below).
		case catalog.OpDropView:
			if !created.has(catalog.OpCreateView, op.ObjectName) {
				add(dropAdvice(fmt.Sprintf("Dropping view '%s' will affect dependent objects.", op.ObjectName)))
			}
		case catalog.OpDropFunction:
			if !created.has(catalog.OpCreateFunction, op.ObjectName) {
				add(dropAdvice(fmt.Sprintf("Dropping function '%s' will affect dependent objects.", op.ObjectName)))
			}
		case catalog.OpDropProcedure:
			if !created.has(catalog.OpCreateProcedure, op.ObjectName) {
				add(dropAdvice(fmt.Sprintf("Dropping procedure '%s' will affect dependent objects.", op.ObjectName)))
			}
		case catalog.OpDropTrigger:
			if !created.has(catalog.OpCreateTrigger, op.ObjectName) {
				add(dropAdvice(fmt.Sprintf("Dropping trigger '%s' on table '%s'.", op.ObjectName, op.ParentObject)))
			}
		case catalog.OpDropEvent:
			if !created.has(catalog.OpCreateEvent, op.ObjectName) {
				add(dropAdvice(fmt.Sprintf("Dropping event '%s'.", op.ObjectName)))
			}

		// Object CREATE branches: a create is a REPLACE when it has a paired drop OR when the
		// object already exists in the current schema (a lone-create redefine). A first-time
		// create (no paired drop, not in currentSchema) produces no advice.
		case catalog.OpCreateView:
			if dropped.has(catalog.OpCreateView, op.ObjectName) || objectExistsInSchema(currentSchema, catalog.OpCreateView, op.ObjectName) {
				add(replaceAdvice(fmt.Sprintf("View '%s' definition will be replaced.", op.ObjectName)))
			}
		case catalog.OpCreateFunction:
			if dropped.has(catalog.OpCreateFunction, op.ObjectName) || objectExistsInSchema(currentSchema, catalog.OpCreateFunction, op.ObjectName) {
				add(replaceAdvice(fmt.Sprintf("Function '%s' definition will be replaced.", op.ObjectName)))
			}
		case catalog.OpCreateProcedure:
			if dropped.has(catalog.OpCreateProcedure, op.ObjectName) || objectExistsInSchema(currentSchema, catalog.OpCreateProcedure, op.ObjectName) {
				add(replaceAdvice(fmt.Sprintf("Procedure '%s' definition will be replaced.", op.ObjectName)))
			}
		case catalog.OpCreateTrigger:
			if dropped.has(catalog.OpCreateTrigger, op.ObjectName) || objectExistsInSchema(currentSchema, catalog.OpCreateTrigger, op.ObjectName) {
				add(replaceAdvice(fmt.Sprintf("Trigger '%s' definition will be replaced.", op.ObjectName)))
			}
		case catalog.OpCreateEvent:
			if dropped.has(catalog.OpCreateEvent, op.ObjectName) || objectExistsInSchema(currentSchema, catalog.OpCreateEvent, op.ObjectName) {
				add(replaceAdvice(fmt.Sprintf("Event '%s' definition will be replaced.", op.ObjectName)))
			}
		default:
		}
	}

	return advices, nil
}

// nameSet groups object names by their CREATE op-type so a drop and a create of the same
// object are bucketed under the same key (dropOpToCreateOp maps the drop type to its create
// type), letting the advice walker pair them. Names are compared case-insensitively because
// MySQL view/routine/trigger/event identities are not case-sensitive.
type nameSet struct {
	m map[catalog.MigrationOpType]map[string]bool
}

func newNameSet() nameSet { return nameSet{m: map[catalog.MigrationOpType]map[string]bool{}} }

func (s nameSet) add(createOp catalog.MigrationOpType, name string) {
	if s.m[createOp] == nil {
		s.m[createOp] = map[string]bool{}
	}
	s.m[createOp][strings.ToLower(name)] = true
}

func (s nameSet) has(createOp catalog.MigrationOpType, name string) bool {
	return s.m[createOp] != nil && s.m[createOp][strings.ToLower(name)]
}

// dropOpToCreateOp maps a DROP op-type for a view/routine/trigger/event to its paired CREATE
// op-type, returning false for any other op-type. Bucketing drops under the create key lets
// the walker detect a drop+create redefinition pair.
func dropOpToCreateOp(t catalog.MigrationOpType) (catalog.MigrationOpType, bool) {
	switch t {
	case catalog.OpDropView:
		return catalog.OpCreateView, true
	case catalog.OpDropFunction:
		return catalog.OpCreateFunction, true
	case catalog.OpDropProcedure:
		return catalog.OpCreateProcedure, true
	case catalog.OpDropTrigger:
		return catalog.OpCreateTrigger, true
	case catalog.OpDropEvent:
		return catalog.OpCreateEvent, true
	default:
		return "", false
	}
}

// isCreateOp reports whether t is a view/routine/trigger/event CREATE op-type.
func isCreateOp(t catalog.MigrationOpType) bool {
	switch t {
	case catalog.OpCreateView, catalog.OpCreateFunction, catalog.OpCreateProcedure, catalog.OpCreateTrigger, catalog.OpCreateEvent:
		return true
	default:
		return false
	}
}

// objectExistsInSchema reports whether an object of the given CREATE kind and name already
// exists in the current (synced) schema. It is used to classify a lone OpCreate<Obj> (no
// paired drop) as a redefinition (object present) versus a first-time create (absent) — the
// view/event redefine case this omni build renders without a paired drop. MySQL is single
// schema; the synced metadata stores it under the empty schema name.
func objectExistsInSchema(currentSchema *model.DatabaseMetadata, createOp catalog.MigrationOpType, name string) bool {
	if currentSchema == nil {
		return false
	}
	sm := currentSchema.GetSchemaMetadata("")
	if sm == nil {
		return false
	}
	switch createOp {
	case catalog.OpCreateView:
		return sm.GetView(name) != nil
	case catalog.OpCreateFunction:
		return sm.GetFunction(name) != nil
	case catalog.OpCreateProcedure:
		return sm.GetProcedure(name) != nil
	case catalog.OpCreateTrigger:
		for _, table := range sm.GetProto().GetTables() {
			for _, trigger := range table.GetTriggers() {
				if strings.EqualFold(trigger.GetName(), name) {
					return true
				}
			}
		}
		return false
	case catalog.OpCreateEvent:
		for _, event := range sm.GetProto().GetEvents() {
			if strings.EqualFold(event.GetName(), name) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func dropAdvice(content string) *storepb.Advice {
	return &storepb.Advice{
		Status:  storepb.Advice_WARNING,
		Code:    code.SDLDropOperation.Int32(),
		Title:   "DROP operation detected",
		Content: content,
	}
}

func replaceAdvice(content string) *storepb.Advice {
	return &storepb.Advice{
		Status:  storepb.Advice_WARNING,
		Code:    code.SDLReplaceOperation.Int32(),
		Title:   "CREATE OR REPLACE operation detected",
		Content: content,
	}
}
