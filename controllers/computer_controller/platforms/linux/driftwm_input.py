# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Sends the adapter's actions to driftwm while the user allows it."""

from __future__ import annotations

from computer_controller.platforms.linux.screen.executor import ScreenInputExecutor

DRIFTWM_INPUT_BACKEND = "driftwm"


class DriftwmInputExecutor(ScreenInputExecutor):
    backend = DRIFTWM_INPUT_BACKEND


__all__ = ["DRIFTWM_INPUT_BACKEND", "DriftwmInputExecutor"]
