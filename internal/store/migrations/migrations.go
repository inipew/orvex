// Package migrations defines the authoritative, ordered SQLite schema
// migrations for ORVEX.
package migrations

import (
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/peerstore"
	"github.com/inipew/orvex/internal/store/sqlite"
	"github.com/inipew/orvex/internal/store/updatestore"
)

// Phase1 returns the fixed, strictly ordered SQLite migrations required by
// Phase 1 storage adapters.
func Phase1() []sqlite.Migration {
	return []sqlite.Migration{
		peerstore.Migration(1),
		updatestore.Migration(2),
	}
}

// Phase2 returns the fixed, strictly ordered SQLite migrations required
// through Phase 2, extending Phase1 non-destructively.
func Phase2() []sqlite.Migration {
	migs := Phase1()
	migs = append(migs,
		updatestore.BootstrapMigration(3),
		appstore.Migration(4),
	)
	return migs
}
