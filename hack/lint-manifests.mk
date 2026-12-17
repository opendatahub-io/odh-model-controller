# Manifest lint profile registry for kube-linter.
#
# Include from the root Makefile (GNU Make):
#
#     include hack/lint-manifests.mk
#
# One explicit target per deployment context calls the generic engine
# (hack/lint-manifests.sh), which lints exactly one profile per
# invocation and never changes when profiles change. Targets are
# enumerated — not a pattern rule — so a mistyped profile name fails
# with "No rule to make target" instead of linting nothing.
#
# Per-profile failure level: findings fail by default. To make one
# profile advisory (findings warn; operational errors still fail), set an
# exported target-specific variable next to its target — a plain
# assignment is not exported to the recipe's environment, so the engine
# would keep the enforcing default — with the rationale and re-arm path
# (delete the override line; tracking issue) in a comment:
#
#     # Vendored manifests; fixes are upstream (tracked in ISSUE-1).
#     # Re-arm: delete the override line.
#     # lint-manifests/vendored-rhai: export KUBE_LINTER_FAIL_ON_FINDINGS = false
#
# Renderer pin: Kustomize v5.7.1 — the repository's validate-manifests.yml
# pin. (The Makefile's KUSTOMIZE_VERSION is v5.5.0; the registry pins the
# newer CI pin because the lint profiles must render exactly what the
# manifest validation workflow renders.)

LINT_PROFILES := odh xks

.PHONY: lint-manifests print-lint-profiles $(addprefix lint-manifests/,$(LINT_PROFILES))

# The two deployment contexts the kserve module operator renders from this
# repository (kserve-module/pkg/kservemodule/constants.go:
# ModelControllerSourcePath = overlays/odh, ModelControllerSourcePathXKS =
# overlays/xks, pulled at incubating). Bases and dev/test overlays
# (config/default, test/config) are inputs or fixtures, not deployment
# contexts.
lint-manifests/odh:
	bash ./hack/lint-manifests.sh odh config/overlays/odh/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@v5.7.1 build --enable-helm config/overlays/odh

lint-manifests/xks:
	bash ./hack/lint-manifests.sh xks config/overlays/xks/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@v5.7.1 build --enable-helm config/overlays/xks

lint-manifests: ## Lint every manifest profile (all run; fails afterwards)
	@failed=0; for profile in $(LINT_PROFILES); do \
	  $(MAKE) --no-print-directory lint-manifests/$$profile || failed=1; done; exit $$failed

print-lint-profiles: ## Print the lint profile list, one per line
	@printf '%s\n' $(LINT_PROFILES)
