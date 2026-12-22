# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Update the controller settings under the sandbox policy."""

import json
import os
from pathlib import Path
import re
import sys
import tempfile
import tomllib

from noca_agent.config import ServiceSettings
from noca_agent.credentials import read_runtime_file


managed_fields = re.compile(
    r"^\s*(base_host|auth_header|auth_token|auth_token_ref|auth_token_file|ca_file|"
    r"(computer_use|browser|terminal_use)_(url|port))\s*="
)
if "auth_token_file" not in ServiceSettings.model_fields:
    raise SystemExit("credential_delivery_unsupported")

settings = json.loads(sys.argv[1])
secret = Path("/dev/shm") / f"noca-credentials-{os.getuid()}" / "service-token"
if settings["use_token"]:
    read_runtime_file(secret)

config = Path(settings["config"])
if config.is_symlink():
    raise SystemExit("sandbox config must not be a symlink")
text = config.read_text()
tomllib.loads(text)

host = settings["host"]
replacement = ["[services]", f"base_host = {json.dumps(host)}"]
for name, port in (("computer_use", 8000), ("browser", 8001), ("terminal_use", 8002)):
    replacement.append(f"{name}_port = {port}")
    url = f"https://{host}:{port}"
    replacement.append(f"{name}_url = {json.dumps(url)}")
if settings["use_token"]:
    replacement.append("auth_header = " + json.dumps(settings["header"]))
    replacement.append("auth_token_file = " + json.dumps(str(secret)))
if settings["ca"]:
    replacement.append("ca_file = " + json.dumps(settings["ca"]))

lines = []
in_services, found_services = False, False
for line in text.splitlines():
    header = line.strip()
    if header.startswith("["):
        in_services = header == "[services]"
        if in_services:
            found_services = True
            lines.extend(replacement)
            continue
    if not (in_services and managed_fields.match(line)):
        lines.append(line)

if not found_services:
    raise SystemExit("sandbox config has no services section")
updated = "\n".join(lines) + "\n"
ServiceSettings.model_validate(tomllib.loads(updated)["services"])

fd, temp_path = tempfile.mkstemp(dir=config.parent)
try:
    with os.fdopen(fd, "w") as handle:
        handle.write(updated)
        handle.flush()
        os.fsync(handle.fileno())
    os.replace(temp_path, config)
finally:
    Path(temp_path).unlink(missing_ok=True)
print("NOCA_RUNTIME_CREDENTIAL_READY")
