package store

// PruneKeyDeleteGatesSQLForTest is the list of the gates the key step of a
// tenant-delete takes before it deletes the keys (pruneKeyDeleteGatesSQL): the
// gate test reads off the delete's statements that the next one asks for the
// first of them. Production never reads it.
const PruneKeyDeleteGatesSQLForTest = pruneKeyDeleteGatesSQL

// RunTenantHoldersSQLForTest is the statement a tenant-delete looks for the run
// writes in flight with (runTenantHoldersSQL), again until it finds none: the
// gate test tells that wait from a poll by it. Production never reads it.
const RunTenantHoldersSQLForTest = runTenantHoldersSQL
