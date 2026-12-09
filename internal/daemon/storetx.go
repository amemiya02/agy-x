package daemon

import "database/sql"

// storeTx aliases the transaction type used by store.Write callbacks.
type storeTx = *sql.Tx
