package main

import "github.com/railwayapp/railway-go-sdk"

// Railway defines the whole project; the CLI supplies the evaluation entry point.
func Railway() railway.Project {
	// SQLite volumes attach to one service and one replica.
	// Declare the existing region and capacity so applying IaC preserves them.
	data := railway.Volume("agents-data", map[string]any{"region": "us-west2", "sizeMB": 5000})
	gateway := railway.ServiceNamed("agents-gateway", railway.ServiceConfig{
		// Wait for GitHub CI so a failing main never deploys.
		"source": railway.Github("aranlucas/agents", map[string]any{"checkSuites": true}),
		// Railpack builds cmd/agents into /app/out and starts ./out.
		// Migrations run at startup,
		// since volumes are unavailable during pre-deploy.
		"build": map[string]any{
			"builder": "RAILPACK",
			// Skip deploys for workflow and Dependabot changes. The parent
			// directory is excluded and re-included so nested exclusions apply.
			"watchPatterns": []string{
				"**",
				"!/.github/",
				"/.github/**",
				"!/.github/workflows/",
				"!/.github/workflows/**",
				"!/.github/dependabot.yml",
				"!/.github/dependabot.yaml",
			},
		},
		"volumeMounts": map[string]any{"/app/.data": data},
		"healthcheck":  "/ready",
		"replicas":     map[string]any{"us-west2": 1},
		"deploy": map[string]any{
			"preDeployCommand": []string{},
			// Serverless keeps the idle gateway's public endpoint available.
			"sleepApplication": true,
			"limitOverride": map[string]any{
				"containers": map[string]any{"cpu": 0.5, "memoryBytes": 500000000},
			},
		},
		"env": map[string]any{
			"APP_ENV": railway.Preserve(),

			// Browser origins and shared-auth access tokens. The audience is
			// per environment; legacy user IDs keep pre-migration rows reachable.
			"ALLOWED_ORIGINS":        railway.Preserve(),
			"AUTH_AUDIENCE":          railway.Preserve(),
			"LEGACY_USER_IDS_BY_SUB": railway.Preserve(),

			// Model providers.
			"GROQ_API_KEY":       railway.Preserve(),
			"MISTRAL_API_KEY":    railway.Preserve(),
			"NVIDIA_NIM_API_KEY": railway.Preserve(),
			"OPENROUTER_API_KEY": railway.Preserve(),

			// Agent-specific credentials.
			"BRAVE_API_KEY":          railway.Preserve(),
			"TRVL_MCP_CLIENT_SECRET": railway.Preserve(),

			// Observability. SENTRY_DSN is unset today; listing it keeps the gateway
			// from planning a delete once it is set in the dashboard.
			"SENTRY_DSN": railway.Preserve(),
		},
	})
	return railway.ProjectNamed("agents", []any{data, gateway})
}
