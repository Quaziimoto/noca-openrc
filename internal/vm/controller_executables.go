// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vm

// Resolve names within the verified active stage. Published service bundles
// retain their original names; new controller builds use the package names.
const posixControllerExecutableResolver = `controller_executable() {
  candidate=$1
  case "$1" in
    computer-interaction-service) candidate=computer_controller ;;
    browser-use-service) candidate=browser_controller ;;
    terminal-use-service) candidate=terminal_controller ;;
  esac
  # This link resolves only while the user's own screen is shared.
  if [ "$candidate" = computer_controller ] && [ -f "$stage/screen_controller" ]; then candidate=screen_controller; fi
  if [ -f "$stage/$candidate" ]; then printf '%s' "$candidate"
  else printf '%s' "$1"
  fi
}
`
