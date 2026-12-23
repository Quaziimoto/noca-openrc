# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Shows voice control's mascot on a real desktop and saves a picture of it.

It needs no microphone and no models. Usage: mascot.py <backend> <file.png>
"""

import os
import subprocess
import sys
import time
from pathlib import Path

from noca_voice import desktop
from PIL import Image

backend, picture = sys.argv[1:]
record = Path(os.environ["XDG_RUNTIME_DIR"]) / "noca-screen-session"
record.mkdir(exist_ok=True)
(record / "NOCA_SCREEN_BACKEND").write_text(backend)


def shot() -> Image.Image:
    if backend == "x11":
        from PIL import ImageGrab

        return ImageGrab.grab(xdisplay=os.environ["DISPLAY"]).convert("RGB")
    subprocess.run(["grim", picture], check=True)
    return Image.open(picture).convert("RGB")


before = shot()
label = desktop.Label(os.environ)
label.show("question", "May I?", "This is a question from the test, long enough to need a second line of text.")
time.sleep(1.5)
after = shot()
after.save(picture)
label.close()
from PIL import ImageChops  # noqa: E402

box = ImageChops.difference(before, after).getbbox()
print("mascot:", "nothing was drawn" if box is None else f"drawn at {box} of {after.size}")
sys.exit(box is None)
