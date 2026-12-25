package identifier

// domainCase pairs a domain's minter with its validator and the prefix that
// separates it from the others.
type domainCase struct {
	name     string
	prefix   string
	mint     func() string
	validate func(string) error
}

func domainCases() []domainCase {
	return []domainCase{
		{"session", "", MustNewSessionID, ValidateSessionID},
		{"installation", "", MustNewInstallationID, ValidateInstallationID},
		{"client mutation", "", MustNewClientMutationID, ValidateClientMutationID},
		{"terminal generation", "", MustNewTerminalGeneration, ValidateTerminalGeneration},
		{"delegate", "dlg_", MustNewDelegateID, ValidateDelegateID},
		{"watch", "watch_", MustNewWatchID, ValidateWatchID},
		{"watch generation", "wg_", MustNewWatchGeneration, ValidateWatchGeneration},
		{"watch delivery", "wd_", MustNewWatchDeliveryID, ValidateWatchDeliveryID},
		{"agent call", "ag_", MustNewAgentCallID, ValidateAgentCallID},
		{"API attempt", "att_", MustNewAPIAttemptID, ValidateAPIAttemptID},
		{"synthetic call", "call_", MustNewSyntheticCallID, ValidateSyntheticCallID},
		{"turn", "t_", MustNewTurnID, ValidateTurnID},
		{"round", "r_", MustNewRoundID, ValidateRoundID},
	}
}
