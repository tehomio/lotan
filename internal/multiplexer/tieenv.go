package multiplexer

// TieEnvKeys returns every environment variable a Client's PaneIDFromEnv may read, across all
// backends: zellij's, herdr's and herdr-core's pane, session and terminal variables. It is a fresh slice
// on every call. terminate.ReadProcEnviron copies ONLY these out of another process's
// environment, so a backend whose PaneIDFromEnv reads a variable missing here sees "" for it
// and its tie check fails closed.
func TieEnvKeys() []string {
	return []string{"ZELLIJ_PANE_ID", "ZELLIJ_SESSION_NAME", "HERDR_PANE_ID", "HERDR_SESSION",
		EnvHerdrCoreInside, EnvHerdrCoreSocket, EnvHerdrCoreScope}
}
