package api

const (
	// OidcTokenEnv environment variable passed through ssh to forward the token
	OidcTokenEnv = "LC_METAL_STACK_OIDC_TOKEN"
	// ProjectEnv environment variable passed through ssh to forward the metal project
	ProjectEnv = "LC_METAL_STACK_PROJECT"
	// ForceEnv environment variable passed through ssh to take over an already active console session, admins only
	ForceEnv = "LC_METAL_STACK_CONSOLE_FORCE"
)
