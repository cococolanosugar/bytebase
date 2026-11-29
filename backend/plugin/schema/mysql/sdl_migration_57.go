package mysql

import (
	"strconv"
	"strings"

	"github.com/pkg/errors"

	"github.com/bytebase/omni/mysql/catalog"

	storepb "github.com/bytebase/bytebase/backend/generated-go/store"
	"github.com/bytebase/bytebase/backend/plugin/schema"
	"github.com/bytebase/bytebase/backend/store/model"
)

// HACK(57): everything here restores the version-aware SDL diff that upstream
// replaced with a hard refusal of servers below 8.0 (unsupportedSDLVersion).
// Upstream's loadCatalog and buildMigrationPlan are deleted by this hack; their
// bodies live on here in version-aware form, so an upstream fix to them must be
// re-ported into these copies. Grep HACK(57) for the hooks planted in
// sdl_migration.go.

// mysqlVersionFor maps a MySQL engine version string (e.g. "5.7.25", "8.0.32", a bare
// "5.7") to the omni catalog Version whose stored form the diff/generate canonicalizer
// must reproduce. The single behavioral split is the utf8mb4 default collation
// (utf8mb4_general_ci on 5.7 vs utf8mb4_0900_ai_ci on 8.0) and integer display widths;
// anything whose leading major is < 8 takes the 5.7 form, otherwise 8.0. The major is
// read off the leading digits so vendor-suffixed strings ("5.7.mysql_aurora.2.11.2")
// classify correctly, which a full semver parse cannot. An empty or unparseable version
// falls back to MySQL80 — the historical default — so callers that cannot supply a
// version keep the existing 8.0 behavior.
func mysqlVersionFor(engineVersion string) catalog.Version {
	v := strings.TrimSpace(engineVersion)
	major, _, _ := strings.Cut(v, ".")
	if n, err := strconv.Atoi(major); err == nil && n < 8 {
		return catalog.MySQL57
	}
	return catalog.MySQL80
}

// explicitDefaultsForTimestampSet returns a leading `SET explicit_defaults_for_timestamp`
// statement that seeds the session variable to version's server-box default, matching what
// LoadSDLWithVersion seeds via the version normalizer.
func explicitDefaultsForTimestampSet(version catalog.Version) string {
	if catalog.NormalizerFor(version).ExplicitDefaultsForTimestamp {
		return "SET explicit_defaults_for_timestamp = 1;\n"
	}
	return "SET explicit_defaults_for_timestamp = 0;\n"
}

// loadCatalogWithVersion parses a schema text and returns a catalog reflecting it, recording
// the target MySQL version on the catalog so the later Diff/GenerateMigration canonicalize
// against the right stored form. LoadSDLWithVersion is the canonical, dependency-aware
// path. LoadSQL is tried only as a fallback for raw dumps containing non-SDL statements
// (e.g. SET, SELECT, LOCK TABLES) that LoadSDL legitimately rejects; the fallback catalog's
// version is set explicitly so it is not left at the New() default. When both fail, the
// LoadSDL error is returned because it is far more diagnostic than LoadSQL's order-dependent
// failures.
func loadCatalogWithVersion(text string, version catalog.Version) (*catalog.Catalog, error) {
	wrapped := withDatabaseContext(text)
	c, sdlErr := catalog.LoadSDLWithVersion(wrapped, version)
	if sdlErr == nil {
		return c, nil
	}
	// SetVersion alone only sets session.Version; it does NOT seed
	// session.explicit_defaults_for_timestamp, which LoadSDLWithVersion seeds from the
	// version normalizer (omni sdl.go) because it governs how a bare TIMESTAMP column
	// materializes at load time. Omni exposes no setter for it, so we prepend an explicit
	// SET to the fallback text: omni's exec handler applies it (before any CREATE TABLE)
	// exactly as it would an in-dump SET, seeding EDFT to this version's server-box default
	// (OFF on 5.7, ON on 8.0). Without this, a 5.7 target taking the LoadSQL fallback keeps
	// the 8.0 default and phantom-diffs against a 5.7 source loaded via LoadSDLWithVersion.
	// A later SET inside the dump still wins (omni processes it afterwards).
	if c, err := catalog.LoadSQL(explicitDefaultsForTimestampSet(version) + wrapped); err == nil {
		c.SetVersion(version)
		return c, nil
	}
	return nil, adjustPrologueError(sdlErr)
}

// buildMigrationPlanWithVersion loads two schema texts into catalogs, diffs them, and
// returns the migration plan. Returns nil if there are no changes. Both catalogs carry the
// same target MySQL version, so Diff (which reads the version off the `to` catalog) and
// GenerateMigration reproduce that version's stored form — a 5.7 schema no longer
// phantom-diffs on the utf8mb4 default collation and never emits utf8mb4_0900_ai_ci.
//
// sessionCtx, when non-nil, carries the per-object session context (sql_mode/charset/
// collation, and event time_zone) of the SOURCE schema. It is stamped onto the source
// (from) catalog via ApplySessionContext AFTER load and BEFORE Diff — the source is where
// the OLD/From objects live, and their original context is what a recreate must restore.
// The context is deliberately not part of any object's declarative identity, so it never
// causes a phantom diff; it is consumed only by the generator's recreate framing.
func buildMigrationPlanWithVersion(sourceText, targetText string, version catalog.Version, sessionCtx *schema.SDLSessionContextMap) (*catalog.MigrationPlan, error) {
	from, err := loadCatalogWithVersion(sourceText, version)
	if err != nil {
		return nil, errors.Wrap(err, "failed to load source schema")
	}
	if sessionCtx != nil {
		from.ApplySessionContext(toCatalogSessionContextMap(sessionCtx))
	}
	to, err := loadCatalogWithVersion(targetText, version)
	if err != nil {
		return nil, errors.Wrap(err, "failed to load target schema")
	}
	diff := catalog.Diff(from, to)
	if diff.IsEmpty() {
		return nil, nil
	}
	return catalog.GenerateMigration(from, to, diff), nil
}

// sdlDropAdvices57 is the 5.7-capable variant of mysqlSDLDropAdvices' plan build; the
// advice walker itself stays in sdl_migration.go.
func sdlDropAdvicesPlan(userSDLText string, currentSchema *model.DatabaseMetadata, engineVersion string) (*catalog.MigrationPlan, error) {
	sourceSDL, err := schema.MetadataToSDL(storepb.Engine_MYSQL, currentSchema)
	if err != nil {
		return nil, err
	}
	// Session context is intentionally not applied here: drop/replace classification
	// depends only on the op TYPES (OpDrop*/OpCreate*), which are identical with or
	// without the recreate framing. Applying context would only add SET wrappers to
	// op.SQL, changing nothing the advice walker inspects.
	return buildMigrationPlanWithVersion(sourceSDL, userSDLText, mysqlVersionFor(engineVersion), nil)
}
