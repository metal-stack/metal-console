# Local test environment for console streams between metal-bmc and metal-console, see README.md.

SHARED := .shared
COMPOSE := docker compose -f docker-compose.yaml
SSH_PORT ?= 2222
MACHINE ?= 00000000-0000-0000-0000-000000000001
PROJECT ?= 11111111-1111-1111-1111-111111111111
SSH := ssh -p $(SSH_PORT) -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o IdentitiesOnly=yes -i $(SHARED)/ssh/user-key

.PHONY: init
init:
	cd .. && go run ./test/fakes init test/$(SHARED)

.PHONY: up
up: init
	METAL_CONSOLE_SSH_PORT=$(SSH_PORT) $(COMPOSE) up --detach --build

.PHONY: down
down:
	$(COMPOSE) down --remove-orphans

.PHONY: clean
clean: down
	rm -rf $(SHARED)

.PHONY: logs
logs:
	$(COMPOSE) logs --follow

# console as admin, add FORCE=true to take over an active session
.PHONY: console-admin
console-admin:
	$(SSH) -t \
		-o SetEnv="LC_METAL_STACK_OIDC_TOKEN=$$(cat $(SHARED)/tokens/admin) LC_METAL_STACK_CONSOLE_FORCE=$(FORCE)" \
		$(MACHINE)@localhost

# console as project member, authenticated by the ssh key stored in the machine allocation
.PHONY: console-user
console-user:
	$(SSH) -t \
		-o SetEnv="LC_METAL_STACK_OIDC_TOKEN=$$(cat $(SHARED)/tokens/user) LC_METAL_STACK_PROJECT=$(PROJECT)" \
		$(MACHINE)@localhost

# runs the integration tests, starts the environment if required and stops it afterwards
# unless KEEP_ENV=true is given
.PHONY: test
test:
	cd .. && KEEP_ENV=$(KEEP_ENV) go test -tags integration -count 1 -v ./test/integration/...
