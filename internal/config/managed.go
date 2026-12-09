package config

// Managed rules are compiled into the binary. They are appended after user
// rules, cannot be disabled, and a user rule with the same id is ignored. The
// policy engine never lets session approvals, profiles or user allow-rules
// downgrade a managed decision; in the `ci` profile force_ask becomes deny.
//
// Command-shaped dangers that a token prefix cannot express (force pushes via
// "+refspec", pipe-to-shell, destructive rm targets) are detected by semantic
// analyzers in internal/policy and reported under these same ids.

// Managed rule ids.
const (
	RuleGitForcePush     = "managed.git-force-push"
	RuleProdDeploy       = "managed.production-deploy"
	RuleDBMigration      = "managed.db-migration"
	RuleSecretRead       = "managed.secret-read"
	RuleDestructive      = "managed.destructive-system"
	RulePipeToShell      = "managed.pipe-to-shell"
	RuleSelfTamper       = "managed.agy-x-tamper"
	RulePublish          = "managed.package-publish"
	RuleSandboxBypass    = "managed.sandbox-bypass"
	RuleOutsideWritable  = "managed.write-outside-roots"
	RuleReadOnlyProfile  = "managed.readonly-profile"
	RuleWorktreeBoundary = "managed.worktree-boundary"
	RuleEscalation       = "sandbox.on-failure-escalation"
	RuleDefault          = "default"
)

// SecretPathGlobs are paths whose content is treated as credentials.
var SecretPathGlobs = []string{
	"**/.env", "**/.env.*", "**/*.env",
	"**/*.pem", "**/*.key", "**/*.p12", "**/*.pfx", "**/*.jks", "**/*.keystore",
	"**/id_rsa", "**/id_rsa.*", "**/id_dsa", "**/id_ecdsa", "**/id_ed25519", "**/id_ed25519.*",
	"**/credentials", "**/credentials.json", "**/credentials.*", "**/service-account*.json",
	"**/*-sa-key.json", "**/client_secret*.json", "**/secrets.*", "**/.secrets", "**/.secrets/**",
	"**/.netrc", "**/.pgpass", "**/.npmrc", "**/.pypirc", "**/.git-credentials",
	"**/.ssh/**", "**/.aws/**", "**/.gnupg/**", "**/.kube/config", "**/.docker/config.json",
	"**/.config/gcloud/**", "**/terraform.tfstate", "**/terraform.tfstate.backup", "**/*.tfvars",
}

// SecretPathExceptions are template files that are safe to read.
var SecretPathExceptions = []string{
	"**/.env.example", "**/.env.sample", "**/.env.template", "**/.env.dist", "**/.env.defaults",
	"**/*.example.env", "**/*.pub", "**/id_rsa.pub", "**/id_ed25519.pub",
}

// ManagedRules returns a fresh copy of the managed rule set.
func ManagedRules() []Rule {
	return []Rule{
		{
			ID: RuleGitForcePush, Decision: "force_ask", Managed: true,
			Description: "Force pushes, remote branch deletion and mirror pushes rewrite shared history.",
			Reason:      "Force-push / remote ref deletion rewrites shared history and always needs explicit human approval.",
			Tools:       []string{"command"},
			Commands: []string{
				"git push --force", "git push -f", "git push --force-with-lease", "git push --force-if-includes",
				"git push --mirror", "git push --delete", "git push -d", "git push --prune",
			},
		},
		{
			ID: RuleProdDeploy, Decision: "force_ask", Managed: true,
			Description: "Production deploys and infrastructure mutations.",
			Reason:      "Deploys and infrastructure changes affect live systems and always need explicit human approval.",
			Tools:       []string{"command"},
			Commands: []string{
				"kubectl apply", "kubectl delete", "kubectl replace", "kubectl patch", "kubectl scale", "kubectl rollout",
				"kubectl drain", "kubectl cordon", "kubectl set", "kubectl edit", "kubectl create",
				"helm install", "helm upgrade", "helm uninstall", "helm rollback", "helm delete",
				"terraform apply", "terraform destroy", "terraform import", "terraform state rm", "terraform state mv",
				"tofu apply", "tofu destroy", "pulumi up", "pulumi destroy", "cdk deploy", "cdk destroy",
				"vercel --prod", "vercel deploy --prod", "vercel promote", "netlify deploy --prod",
				"firebase deploy", "fly deploy", "flyctl deploy", "heroku releases:rollback",
				"gcloud app deploy", "gcloud run deploy", "gcloud functions deploy", "gcloud deploy",
				"aws cloudformation deploy", "aws cloudformation delete-stack", "aws s3 rm", "aws s3 sync --delete",
				"aws ecs update-service", "aws lambda update-function-code",
				"serverless deploy", "sls deploy", "sam deploy", "eb deploy", "ansible-playbook",
				"docker push", "wrangler deploy", "wrangler publish",
			},
		},
		{
			ID: RuleDBMigration, Decision: "force_ask", Managed: true,
			Description: "Database schema migrations and destructive data operations.",
			Reason:      "Database migrations can be irreversible and always need explicit human approval.",
			Tools:       []string{"command"},
			Commands: []string{
				"prisma migrate deploy", "prisma migrate reset", "prisma migrate resolve", "prisma db push", "prisma db execute",
				"npx prisma migrate deploy", "npx prisma migrate reset", "npx prisma db push",
				"rails db:migrate", "rails db:rollback", "rails db:drop", "rails db:reset", "rails db:schema:load",
				"rake db:migrate", "rake db:rollback", "rake db:drop", "bin/rails db:migrate",
				"alembic upgrade", "alembic downgrade", "flyway migrate", "flyway clean", "liquibase update", "liquibase rollback",
				"knex migrate:latest", "knex migrate:rollback", "sequelize db:migrate", "npx sequelize db:migrate",
				"python manage.py migrate", "python3 manage.py migrate", "django-admin migrate",
				"goose up", "goose down", "goose reset", "migrate up", "migrate down", "migrate drop",
				"atlas migrate apply", "atlas schema apply", "drizzle-kit push", "drizzle-kit migrate",
				"supabase db push", "supabase db reset", "dbmate up", "dbmate down", "dbmate drop",
				"typeorm migration:run", "npx typeorm migration:run", "mikro-orm migration:up",
			},
		},
		{
			ID: RuleSecretRead, Decision: "force_ask", Managed: true,
			Description: "Reading credential files (.env, keys, cloud credentials).",
			Reason:      "This reads a credentials file; secrets must not enter the model context without explicit human approval.",
			Tools:       []string{"read", "command", "write"},
			Paths:       SecretPathGlobs,
			ExceptPaths: SecretPathExceptions,
		},
		{
			ID: RuleDestructive, Decision: "deny", Managed: true,
			Description: "System-destroying commands.",
			Reason:      "This command can destroy the system or the home directory and is never allowed.",
			Tools:       []string{"command"},
			Commands: []string{
				"mkfs", "mkfs.ext4", "mkfs.xfs", "mkfs.vfat", "diskutil eraseDisk", "diskutil eraseVolume", "diskutil zeroDisk",
				"format c:", "shutdown", "reboot", "halt", "poweroff", "init 0", "init 6",
			},
		},
		{
			ID: RulePipeToShell, Decision: "force_ask", Managed: true,
			Description: "Piping downloaded content into an interpreter (curl | sh).",
			Reason:      "Executing code downloaded from the network is a supply-chain risk and needs explicit human approval.",
			Tools:       []string{"command"},
		},
		{
			ID: RuleSelfTamper, Decision: "deny", Managed: true,
			Description: "Disabling or modifying agy-x itself or its time machine.",
			Reason:      "Modifying agy-x's own hooks, binary, policy store or shadow history is not allowed from inside a session.",
			Tools:       []string{"write", "command"},
			Paths: []string{
				"**/.agy-x/shadow/**", "**/plugins/agy-x/**", "**/plugin_data/agy-x/**",
			},
			Commands: []string{
				"agy plugin disable agy-x", "agy plugin uninstall agy-x", "agy plugins disable agy-x", "agy plugins uninstall agy-x",
				// The agy-x control CLI is for the user; the model uses the MCP
				// tools, which the daemon authorizes.
				"agy-x ctl trust", "agy-x ctl profile", "agy-x ctl shutdown", "agy-x ctl init", "agy-x daemon",
			},
		},
		{
			ID: RulePublish, Decision: "force_ask", Managed: true,
			Description: "Publishing packages and releases.",
			Reason:      "Publishing a package or release is public and irreversible; it needs explicit human approval.",
			Tools:       []string{"command"},
			Commands: []string{
				"npm publish", "pnpm publish", "yarn publish", "yarn npm publish", "cargo publish", "twine upload",
				"python -m twine upload", "poetry publish", "gem push", "gh release create", "gh release upload",
				"goreleaser release", "mvn deploy", "gradle publish", "dotnet nuget push", "pod trunk push",
			},
		},
	}
}
