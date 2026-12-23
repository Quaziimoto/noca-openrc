# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Speech engines (sherpa-onnx) and sound. Everything runs on this computer."""

import subprocess
import threading
import time
from collections.abc import Callable
from pathlib import Path

import numpy as np
import sherpa_onnx as so

from .listener import BLOCK, RATE
from .wake import WakePhrase

# How the spotter may hear "Hey Noca", in the phonemes of its lexicon.
_NOCA = [
    "HH EY1 N OW1 K AH0", "HH EY1 N OW1 K AA1", "HH EY1 N OW1 G AH0", "HH IY0 N OW1 K AH0",
    "HH AY1 N OW1 K AH0", "EY1 N OW1 K AH0", "HH EY1 N OW0 K AH0", "HH EY1 N AH0 K AH0",
    "HH EY1 N UW1 K AH0",
]  # fmt: skip
# Sensitive on purpose: the recognised words decide in the end.
_BOOST, _THRESHOLD, _PATHS = 2.0, 0.05, 16


def pronunciations(phrase: str, lexicon: Path) -> list[str]:
    words = phrase.upper().split()
    if words == ["HEY", "NOCA"]:
        return _NOCA
    wanted: dict[str, list[str]] = {}
    for line in lexicon.read_text(encoding="utf-8").splitlines():
        word, _, sounds = line.partition(" ")
        if word in words:
            wanted.setdefault(word, []).append(sounds.strip())
    missing = [word for word in words if word not in wanted]
    if missing:
        raise ValueError(f"I do not know how to pronounce {', '.join(missing).title()}; choose common English words")
    found = [""]
    for word in words:
        found = [f"{start} {sounds}".strip() for start in found for sounds in wanted[word]]
    return found[:12]


class Engines:
    """The listening half, used from one thread."""

    def __init__(self, models: Path, phrase: WakePhrase, runtime: Path) -> None:
        folder, part = models / "kws", "epoch-13-avg-2-chunk-16-left-64"
        keywords = runtime / "keywords.txt"
        lines = [f"{sounds} :{_BOOST} #{_THRESHOLD} @WAKE\n" for sounds in pronunciations(phrase.phrase, folder / "en.phone")]
        keywords.write_text("".join(lines), encoding="utf-8")
        self._spotter = so.KeywordSpotter(
            tokens=str(folder / "tokens.txt"), encoder=str(folder / f"encoder-{part}.int8.onnx"),
            decoder=str(folder / f"decoder-{part}.onnx"), joiner=str(folder / f"joiner-{part}.int8.onnx"),
            keywords_file=str(keywords), num_threads=1, max_active_paths=_PATHS,
        )  # fmt: skip
        self._stream = self._spotter.create_stream()
        config = so.VadModelConfig()
        config.silero_vad.model = str(models / "silero_vad.onnx")
        config.silero_vad.min_silence_duration = 0.1
        config.silero_vad.max_speech_duration = 70
        config.sample_rate = RATE
        self._vad = so.VoiceActivityDetector(config, buffer_size_in_seconds=80)
        asr = models / "asr"
        self._recogniser = so.OfflineRecognizer.from_transducer(
            encoder=str(asr / "encoder.int8.onnx"), decoder=str(asr / "decoder.int8.onnx"),
            joiner=str(asr / "joiner.int8.onnx"), tokens=str(asr / "tokens.txt"),
            num_threads=4, model_type="nemo_transducer",
        )  # fmt: skip

    def spotted(self, block: np.ndarray) -> bool:
        self._stream.accept_waveform(RATE, block)
        found = False
        while self._spotter.is_ready(self._stream):
            self._spotter.decode_stream(self._stream)
            if self._spotter.get_result(self._stream):
                found = True
                self._spotter.reset_stream(self._stream)
        return found

    def speaking(self, block: np.ndarray) -> bool:
        self._vad.accept_waveform(block)
        while not self._vad.empty():
            self._vad.pop()
        return self._vad.is_speech_detected()

    def text(self, samples: np.ndarray) -> str:
        stream = self._recogniser.create_stream()
        stream.accept_waveform(RATE, samples)
        self._recogniser.decode_stream(stream)
        return stream.result.text.strip()


MOUTH_STEP = 0.08  # seconds


def mouth_shapes(samples: np.ndarray, rate: int) -> np.ndarray:
    """How far the mouth is open during each step of the sound: 0, 1 or 2."""
    size = int(rate * MOUTH_STEP)
    padded = np.pad(samples, (0, -len(samples) % size)).reshape(-1, size)
    loudness = np.sqrt((padded**2).mean(axis=1))
    return np.digitize(loudness, [0.15 * loudness.max(initial=1e-3), 0.5 * loudness.max(initial=1e-3)])


class Voice:
    """The speaking half."""

    def __init__(self, models: Path) -> None:
        folder = models / "tts"
        vits = so.OfflineTtsVitsModelConfig(
            model=str(next(folder.glob("*.onnx"))), tokens=str(folder / "tokens.txt"), data_dir=str(folder / "espeak-ng-data")
        )
        self._tts = so.OfflineTts(so.OfflineTtsConfig(model=so.OfflineTtsModelConfig(vits=vits, num_threads=4)))
        self._lock = threading.Lock()
        self._playing: subprocess.Popen | None = None
        self._turn = 0
        self._mouth: tuple[float, np.ndarray] | None = None

    def say(self, text: str) -> None:
        """Speak, and return when finished or silenced."""
        turn = self._turn
        audio = self._tts.generate(text[:1200], sid=0, speed=1.05)
        if turn == self._turn:
            samples = np.array(audio.samples, dtype=np.float32)
            self._mouth = (time.monotonic() + 0.1, mouth_shapes(samples, audio.sample_rate))
            try:
                self._play(samples, audio.sample_rate, turn)
            finally:
                self._mouth = None

    def mouth(self) -> int | None:
        """The shape of the mouth right now, or None when not speaking."""
        speaking = self._mouth
        if speaking is None:
            return None
        step = int((time.monotonic() - speaking[0]) / MOUTH_STEP)
        return int(speaking[1][step]) if 0 <= step < len(speaking[1]) else 0

    def chime(self, up: bool = True) -> None:
        notes = (660, 880) if up else (660, 440)
        t = np.arange(int(0.08 * 24000)) / 24000
        sound = np.concatenate([np.sin(2 * np.pi * note * t) * np.hanning(len(t)) for note in notes])
        threading.Thread(target=self._play, args=((0.25 * sound).astype(np.float32), 24000, self._turn), daemon=True).start()

    def silence(self) -> None:
        with self._lock:
            self._turn += 1
            if self._playing is not None:
                self._playing.kill()

    def _play(self, samples: np.ndarray, rate: int, turn: int) -> None:
        with self._lock:
            if turn != self._turn:
                return
            process = self._playing = subprocess.Popen(
                ["pacat", "--playback", "--format=float32le", f"--rate={rate}", "--channels=1", "--latency-msec=60", "--client-name=NOCA voice"],
                stdin=subprocess.PIPE, stderr=subprocess.DEVNULL,
            )  # fmt: skip
        try:
            process.communicate(samples.tobytes(), timeout=180)
        except (BrokenPipeError, subprocess.TimeoutExpired):
            process.kill()


def microphone(feed: Callable[[np.ndarray], None], stopping: threading.Event) -> None:
    """Read the microphone until stopped. Raises if it goes away."""
    process = subprocess.Popen(
        ["parecord", "--raw", "--format=s16le", f"--rate={RATE}", "--channels=1", "--latency-msec=40", "--client-name=NOCA voice"],
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
    )  # fmt: skip
    try:
        while not stopping.is_set():
            data = process.stdout.read(BLOCK * 2)
            if len(data) < BLOCK * 2:
                raise RuntimeError("the microphone stopped")
            feed(np.frombuffer(data, np.int16).astype(np.float32) / 32768)
    finally:
        process.kill()
