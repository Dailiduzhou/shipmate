.DEFAULT_GOAL := self-check
.PHONY: self-check dev-up smoke dev-down

self-check:
	go test -mod=readonly -race -timeout=60s ./...
	go -C student-app test -mod=readonly -timeout=60s ./cmd/... ./internal/...
	python3 -B -m unittest discover -s agent/analyzer -p 'test_*.py'
	python3 -B -m unittest discover -s agent/adapters -p 'test_*.py'
	python3 -B -m agent.analyzer.selfcheck
	python3 -B scripts/migration-lint.py --self-test
	python3 -B scripts/github-setup.py --self-test
	python3 -B -m unittest discover -s tests/acceptance -p 'test_*.py'
	bash -n scripts/bootstrap.sh scripts/backup-db.sh scripts/restore-verify.sh scripts/lib/common.sh
	bash scripts/bootstrap.sh --dry-run

dev-up smoke dev-down:
	$(MAKE) -C student-app $@
