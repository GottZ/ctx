package store

// BlockSizesOf and BlockSizesSQL are the two sides of the count of issue #569
// — Go before a statement, PostgreSQL inside it — for the test in package
// store_test that holds them to the same number.
func BlockSizesOf(tags []string, metadata map[string]any) [3]int {
	s := sizesOf(tags, metadata)
	return [3]int{s.tags, s.metadata, s.local}
}

func BlockSizesSQL(tags, metadata string) string {
	return `SELECT ` + blockSizesSQL(tags, metadata)
}
