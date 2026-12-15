.DEFAULT_GOAL := self-check
.PHONY: self-check dev-up smoke dev-down stage verify-sec verify-deploy verify-dr evidence-pack verify-all

# 离线门禁：不需要真实 GitHub / docker / 云主机即可执行。
self-check:
	@set +e; fails=0; \
	step() { name="$$1"; shift; "$$@"; rc=$$?; \
	  if [ $$rc -eq 0 ]; then printf 'SELF-CHECK: PASS %s\n' "$$name"; \
	  else printf 'SELF-CHECK: FAIL %s\n' "$$name"; fails=$$((fails+1)); fi; }; \
	pyunit() { name="$$1"; dir="$$2"; \
	  if ! find "$$dir" -name 'test_*.py' -print -quit 2>/dev/null | grep -q .; then \
	    printf 'SELF-CHECK: SKIP %s (no test files in %s)\n' "$$name" "$$dir"; return 0; fi; \
	  step "$$name" python3 -B -m unittest discover -s "$$dir" -p 'test_*.py'; }; \
	step go-test go test -mod=readonly -race -timeout=120s ./...; \
	step student-app go -C student-app test -mod=readonly -timeout=60s ./cmd/... ./internal/...; \
	pyunit agent/analyzer agent/analyzer; \
	pyunit agent/adapters agent/adapters; \
	pyunit agent/graph agent/graph; \
	pyunit agent/tests agent/tests; \
	step analyzer-selfcheck python3 -B -m agent.analyzer.selfcheck; \
	step migration-lint python3 -B scripts/migration-lint.py --self-test; \
	step github-setup python3 -B scripts/github-setup.py --self-test; \
	step generate-oci-spec python3 -B scripts/generate-oci-spec.py --self-test; \
	pyunit tests/acceptance tests/acceptance; \
	step bash-syntax bash -n scripts/bootstrap.sh scripts/backup-db.sh scripts/restore-verify.sh scripts/lib/common.sh; \
	step bootstrap-dry-run bash scripts/bootstrap.sh --dry-run; \
	step bootstrap-stateless-dry-run bash scripts/bootstrap.sh --dry-run --profile web-stateless --mode solo --with-controlplane; \
	if [ $$fails -eq 0 ]; then printf 'SELF-CHECK: summary ALL PASS\n'; \
	else printf 'SELF-CHECK: summary FAIL (%d steps failed)\n' $$fails; exit 1; fi

dev-up smoke dev-down:
	$(MAKE) -C student-app $@

# ---------------------------------------------------------------------------
# 全链路环境验收（需要真实 GitHub 双仓 / docker 宿主 / KCI / 云主机）
#
# run.py 契约（tests/acceptance/run.py）：
#   0   全部用例通过（证据落在 --out 目录）
#   1   有用例失败（见 summary.json 的 failed）
#   77  前置环境缺失，用例被 skip —— 门禁视为「未验证」，make 同样失败，
#       绝不把不可执行当作通过（Fail-Closed）。
#   注意：--out 目录每次运行都会新建 evidence/<UTC 时间戳>/，evidence/ 已被 .gitignore 忽略。
# ---------------------------------------------------------------------------
ACCEPTANCE_OUT ?= evidence

# 一次性准备 acceptance 宿主：构建四个守护端二进制、PKI、PG 三账号、本地
# registry、候选镜像 + expand overlay、宿主 fixture 与 backup.env/age key，
# 并写 $SHIPMATE_STAGE_DIR/host 标记。之后 verify-* 复用同一套 stage。
stage:
	python3 -B tests/acceptance/run.py --stage --out $(ACCEPTANCE_OUT)

verify-sec:
	python3 -B tests/acceptance/run.py --suite sec --out $(ACCEPTANCE_OUT)

verify-deploy:
	python3 -B tests/acceptance/run.py --suite deploy --out $(ACCEPTANCE_OUT)

verify-dr:
	python3 -B tests/acceptance/run.py --suite dr --out $(ACCEPTANCE_OUT)

evidence-pack:
	python3 -B tests/acceptance/run.py --suite evidence --out $(ACCEPTANCE_OUT)

verify-all: verify-sec verify-deploy verify-dr evidence-pack
