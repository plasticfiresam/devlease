.DEFAULT_GOAL := flutter-help

DEVLEASE ?= devlease
FLUTTER ?= flutter
DEVLEASE_TTL ?= 20m
DEVLEASE_WAIT ?= 20m
# Optional selectors, e.g. --profile phone --os 27.0 or --device UDID.
DEVLEASE_ARGS ?=

.PHONY: flutter-help flutter-ios flutter-android
flutter-help:
	@printf '%s\n' 'flutter-ios / flutter-android: lease one device and run Flutter'

flutter-ios flutter-android:
	@if [ -n "$${DEVLEASE_LEASE:-}" ]; then \
		printf '%s\n' 'already inside devlease: call Flutter directly with DEVLEASE_SERIAL' >&2; \
		exit 2; \
	fi; \
	exec $(DEVLEASE) run --kind $(@:flutter-%=%) --ttl "$(DEVLEASE_TTL)" \
		--wait "$(DEVLEASE_WAIT)" $(DEVLEASE_ARGS) --boot --note "Flutter $(@:flutter-%=%)" -- \
		sh -c 'exec "$$@" run -d "$$DEVLEASE_SERIAL"' sh $(FLUTTER)
