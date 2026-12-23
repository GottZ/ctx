package store

// LeftOutIndexesForTest are the indexes SettleIndexes builds: name and
// definition.
func LeftOutIndexesForTest() [][2]string {
	out := make([][2]string, len(leftOutIndexes))
	for i, x := range leftOutIndexes {
		out[i] = [2]string{x.name, x.def}
	}
	return out
}

// BlockIdentityDefForTest is the definition of the identity's index.
var BlockIdentityDefForTest = blockIdentity.def

// EmbedParkedPageForTest is the number of blocks one transaction of
// SettleEmbedParked holds.
const EmbedParkedPageForTest = embedParkedPage
