#!/usr/bin/env bash
# test-web-browser.sh: make test-web-browser's entry point.
# Runs the Playwright E2E smoke suite against a real evener hub serving the
# embedded production frontend and a scripted fakellm provider (launched by
# playwright.config.ts via `evener-dev dev web-e2e-server`).
#
# The Makefile prerequisite (`build-runtime`) builds ./evener (with fresh
# embedded frontend/dist) and ./evener-dev before invoking this script.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
cd "$script_dir/../../cmd/evener-hub/frontend"
exec env NODE_DISABLE_COMPILE_CACHE=1 ./node_modules/.bin/playwright test "$@"
