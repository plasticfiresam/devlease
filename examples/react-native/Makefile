.DEFAULT_GOAL := rn-help

DEVLEASE ?= devlease
RN_CLI ?= ./node_modules/.bin/react-native
DEVLEASE_TTL ?= 20m
DEVLEASE_WAIT ?= 20m
# Lease selectors only: --profile, --os, --device.
DEVLEASE_ARGS ?=

.PHONY: rn-help rn-ios rn-android
rn-help:
	@printf '%s\n' 'rn-ios / rn-android: lease one device and run the local Community CLI'

rn-ios rn-android:
	@if [ -n "$${DEVLEASE_LEASE:-}" ]; then \
		printf '%s\n' 'already inside devlease: call the local CLI directly with DEVLEASE_SERIAL' >&2; \
		exit 2; \
	fi; \
	if [ ! -x "$(RN_CLI)" ]; then \
		printf '%s\n' 'local React Native CLI is unavailable; no installation attempted' >&2; \
		exit 127; \
	fi; \
	exec $(DEVLEASE) run --kind $(@:rn-%=%) --ttl "$(DEVLEASE_TTL)" \
		--wait "$(DEVLEASE_WAIT)" $(DEVLEASE_ARGS) --boot --note "React Native $(@:rn-%=%)" -- \
		sh -c 'set -eu; \
			serial=$${DEVLEASE_SERIAL:?DEVLEASE_SERIAL must be nonempty}; \
			cli=$$1; platform=$$2; \
			help=$$("$$cli" "run-$$platform" --help) || exit $$?; \
			if [ "$$platform" = android ]; then \
				if printf "%s\n" "$$help" | grep -Eq -- "(^|[[:space:],])--device([[:space:]=]|$$)"; then flag=--device; \
				elif printf "%s\n" "$$help" | grep -Eq -- "(^|[[:space:],])--deviceId([[:space:]=]|$$)"; then flag=--deviceId; \
				else printf "%s\n" "local CLI has no exact Android device option" >&2; exit 2; fi; \
			else \
				flag=--udid; \
				printf "%s\n" "$$help" | grep -Eq -- "(^|[[:space:],])--udid([[:space:]=]|$$)" || \
					{ printf "%s\n" "local CLI has no --udid option" >&2; exit 2; }; \
			fi; \
			exec "$$cli" "run-$$platform" "$$flag" "$$serial" --no-packager' sh "$(RN_CLI)" $(@:rn-%=%)
