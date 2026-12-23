# SPDX-FileCopyrightText: Copyright (c) 2026 NOCA OpenRC port contributors
# SPDX-License-Identifier: Apache-2.0

"""Find the wake phrase in recognised text.

The recogniser has never seen the name, so it writes "Noka" or "Hinoka". The
comparison is therefore by sound and forgiving, but ordinary words that sound
alike ("no car", "Noah") are refused.
"""

import re

_WORD = re.compile(r"[a-z0-9']+")
_LOOKALIKES = frozenset(
    "car cars card cards call calls cap cat care cash can come coke clue cause good god "
    "girl gun guns gain one more way not noah nora monica nobody "
    "took take taker token look like make made knock knocks".split()
)
# Spellings the recogniser uses for a name it does not know.
_ALSO_HEARD = {"heynoca": ("heynova",)}
_STOP = re.compile(r"(please )?(stop|stopped|stops|cancel|never ?mind|be quiet|shut up)( it| that| now| please)*")
_OFF = re.compile(r"(please )?turn (yourself )?off( now| please)*")
_YES = re.compile(
    r"(yes|yeah|yep|yup|sure|okay|ok|correct|please do|do it|go ahead|go for it)"
    r"( yes| please| sure| do it| go ahead| go for it| thanks| thank you| that's right| send it| buy it| delete it)*"
)


def _sound(text: str) -> str:
    text = re.sub("ck|c|q|g", "k", text.lower())
    text = re.sub("e[iy]|a[iy]", "e", text).replace("hi", "he")
    return re.sub(r"(.)\1", r"\1", text)


def _distance(left: str, right: str) -> int:
    row = list(range(len(right) + 1))
    for i, a in enumerate(left, 1):
        new = [i]
        for j, b in enumerate(right, 1):
            new.append(min(row[j] + 1, new[-1] + 1, row[j - 1] + (a != b)))
        row = new
    return row[-1]


def _consonants(sound: str) -> str:
    # H comes and goes: "Hey" is also heard as "A" or "Hi".
    return re.sub("[aeiouyh]", "", sound)


class WakePhrase:
    def __init__(self, phrase: str) -> None:
        words = _WORD.findall(phrase.lower())
        if len(words) < 2:
            raise ValueError("the wake phrase needs at least two words, such as 'Hey Noca'")
        self.phrase = phrase
        self._words = len(words)
        joined = "".join(words)
        self._target = _sound(joined)
        self._also = {_sound(other) for other in _ALSO_HEARD.get(joined, ())}
        self._refused = _LOOKALIKES - set(words)
        self._allowed = max(1, len(self._target) // 6)
        self._short = len(self._target) < 8

    def command(self, text: str, *, anywhere: bool = False) -> str | None:
        """What follows the phrase, or None when the text does not start with it."""
        matches = list(_WORD.finditer(text.lower()))
        words = [match.group() for match in matches]
        best = None
        for start in range(len(words) if anywhere else min(2, len(words))):
            for count in range(1, self._words + 2):
                part = words[start : start + count]
                if len(part) < count or self._refused & set(part):
                    continue
                sound = _sound("".join(part))
                distance = 0 if sound in self._also else _distance(sound, self._target)
                same = sound in self._also or _consonants(sound) == _consonants(self._target)
                # Vowels are heard loosely, consonants are not.
                allowed = self._allowed + (same and sound[-1:] == self._target[-1:])
                if (same or not self._short) and distance <= allowed and (best is None or distance < best[0]):
                    best = (distance, matches[start + count - 1].end())
        return None if best is None else text[best[1] :].strip(" ,.!?;:-")


def is_stop(command: str) -> bool:
    return bool(_STOP.fullmatch(" ".join(_WORD.findall(command.lower()))))


def is_off(command: str) -> bool:
    """Only the whole phrase: "turn off the lights" is a request like any other."""
    return bool(_OFF.fullmatch(" ".join(_WORD.findall(command.lower()))))


# A sentence that ends in one of these goes on after a pause.
_DANGLING = frozenset(
    "a an the my your his her its our their this these some any every and or but so because if when while which who "
    "whose that then than as to for from with without of in on at by about into onto over under between is are was "
    "were be can could will would should please also maybe um uh uhm hmm er like say says saying called named "
    "find show up open search look write type tell ask remind send play go put make get give want need me".split()
)


def sounds_unfinished(text: str) -> bool:
    words = _WORD.findall(text.lower())
    return text.rstrip().endswith(("...", ",", "-")) or bool(words) and words[-1] in _DANGLING


def is_yes(answer: str | None) -> bool:
    """Only a clear yes. Anything else, silence included, is a no."""
    return answer is not None and bool(_YES.fullmatch(" ".join(_WORD.findall(answer.lower()))))
