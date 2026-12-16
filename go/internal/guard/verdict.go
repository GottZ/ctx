package guard

// The LLM verdict (guard.verdict=llm, decision 2026-12-16): the cosine
// collects candidates, a language model gives the verdict. Measured before it
// was built — .project/plan-harrier-2026-12-16/GUARD-LLM.md: on a held-out
// set of 638 read pairs the verdict archived no pair whose newer block holds
// something the older one lacks, lost no update, and found the duplicates the
// 0.98 cosine found and more. This file holds the guard's side of it — the
// modes, the batch's part (no archive, flag for a verdict) and the database
// side of the verdict pass; the model call lives in package dream, which
// owns the chains the call walks (dream.RunGuardVerdicts).

// The values of guard.verdict. They live here, next to the batch that reads
// them, for the reason dream.DecideModeOff lives next to its resolver: the
// config validates against the consumer's vocabulary.
const (
	// VerdictOff is the cosine verdict: above the type's duplicate
	// threshold the batch archives, above the review threshold the block
	// waits for a person. The shipped default.
	VerdictOff = "off"
	// VerdictLLM hands the final verdict to the verdict pass: the batch
	// archives nothing and flags every block whose nearest neighbour reaches
	// the review threshold.
	VerdictLLM = "llm"
)

// VerdictBatchMax and VerdictCandidatesMax bound guard.verdict_batch and
// guard.verdict_candidates (config V76): one pass per tenant stays within
// VerdictBatchMax × VerdictCandidatesMax pairs.
const (
	VerdictBatchMax      = 500
	VerdictCandidatesMax = 10
)

// verdictNoArchive is the duplicate threshold a batch under guard.verdict=llm
// checks with: above every similarity a cosine can have, so the check answers
// needs_review or clean and never near_duplicate — the batch never archives.
const verdictNoArchive = 2.0
