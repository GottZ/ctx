package dream

import "github.com/GottZ/ctx/internal/promptguard"

// dailyPromptAtCeiling is the German report's user prompt at the pipeline's
// ceiling, where a day of the shipped block types is shown whole.
func dailyPromptAtCeiling(date string, decisions []dailyDecisionStat, dreamLinks []dailyDreamLinkStat, structLinks []dailyStructuralLinkStat, newBlocks []dailyNewBlock, guardQueue *dailyGuardStat) string {
	user, _, _ := buildDailyPrompt(dailyInputs{Date: date, Decisions: decisions, DreamLinks: dreamLinks,
		StructLinks: structLinks, NewBlocks: newBlocks, GuardQueue: guardQueue, Budget: promptguard.BudgetDailyReport})
	return user
}
