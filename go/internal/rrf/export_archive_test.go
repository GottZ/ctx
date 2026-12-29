package rrf

// BuildRerankJudgePromptWithForTest is the judge's pure builder for the call
// archive's test (#680): the archived inputs render the prompt sent.
func BuildRerankJudgePromptWithForTest(nonce, query string, docs []SearchResult, budget int) (system, user string) {
	return buildRerankJudgePromptWith(nonce, query, docs, budget)
}
