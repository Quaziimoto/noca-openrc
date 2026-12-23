"""Per-desktop physical-input ownership and bounded cleanup authority."""

from __future__ import annotations

import ctypes
import os
import platform
import secrets
import threading
import time
from contextlib import contextmanager
from dataclasses import dataclass, field
from datetime import datetime, timezone
from enum import Enum
from typing import Callable, Mapping

from computer_controller.contracts.outcomes import CleanupResult, CleanupStatus
from computer_controller.contracts.scalars import (
    MouseButton,
    OwnerId,
    canonical_desktop_resource_key,
)
from computer_controller.contracts.scheduler import (
    PhysicalInputAcquire,
    PhysicalInputToken,
)
ReleaseCallback = Callable[[], bool | None]
Clock = Callable[[], int]
DEFAULT_CLEANUP_TIMEOUT_NS = 5_000_000_000
CLEANUP_RETRY_WAIT_NS = 50_000_000
MODIFIER_KEYS = {
    "alt",
    "altleft",
    "altright",
    "command",
    "ctrl",
    "ctrlleft",
    "ctrlright",
    "option",
    "shift",
    "shiftleft",
    "shiftright",
    "win",
    "winleft",
    "winright",
}


class PhysicalInputError(RuntimeError):
    """Base error for physical-input authority failures."""


class PhysicalInputDeadlineExceeded(PhysicalInputError):
    """Raised when an input sequence cannot continue before its deadline."""


class PhysicalInputCancelled(PhysicalInputError):
    """Raised when the request, disconnect, or service cancels a sequence."""


class PhysicalInputUnavailable(PhysicalInputError):
    """Raised when input is shutting down or unresolved cleanup blocks use."""


class PhysicalInputTokenError(PhysicalInputError):
    """Raised for a stale, foreign, or already-released token."""


class CancellationState:
    """Thread-safe cancellation state shared by request and worker thread."""

    def __init__(self) -> None:
        self._event = threading.Event()

    def cancel(self) -> None:
        self._event.set()

    @property
    def cancelled(self) -> bool:
        return self._event.is_set()


class _HeldState(str, Enum):
    PENDING = "pending"
    HELD = "held"
    UNCERTAIN = "uncertain"


@dataclass
class _ReleaseAttempt:
    done: threading.Event = field(default_factory=threading.Event)
    completed: bool = False
    outcome: bool | None = None


@dataclass
class _HeldButton:
    button: MouseButton
    backend: str
    release: ReleaseCallback
    owner_id: OwnerId
    owner_identity: object
    state: _HeldState = _HeldState.HELD
    attempt: _ReleaseAttempt | None = None


@dataclass
class _HeldKey:
    key: str
    diagnostic_key: str
    backend: str
    modifier: bool
    release: ReleaseCallback
    owner_id: OwnerId
    owner_identity: object
    state: _HeldState = _HeldState.HELD
    attempt: _ReleaseAttempt | None = None


HeldInput = _HeldButton | _HeldKey


@dataclass(frozen=True)
class HeldInputInventory:
    """One atomic owner-bound held-input inventory for adapter cleanup."""

    buttons: tuple[MouseButton, ...]
    non_modifier_keys: tuple[str, ...]
    modifier_keys_reverse_order: tuple[str, ...]


@dataclass
class _DesktopState:
    condition: threading.Condition = field(
        default_factory=lambda: threading.Condition(threading.RLock())
    )
    active: "PhysicalInputSession | None" = None
    cleanup_owner_id: OwnerId | None = None
    waiters: int = 0
    held_buttons: list[_HeldButton] = field(default_factory=list)
    held_keys: list[_HeldKey] = field(default_factory=list)
    cleanup_unknown: bool = False
    cleanup_running: bool = False
    cleanup_attempted: bool = False
    cleanup_released_buttons: list[MouseButton] = field(default_factory=list)
    cleanup_released_keys: list[str] = field(default_factory=list)
    expired_owner: bool = False
    native_dispatch_in_flight: int = 0
    cleanup_requested: bool = False
    last_cleanup: CleanupResult | None = None


def _utc_timestamp() -> str:
    return (
        datetime.now(timezone.utc)
        .isoformat(timespec="milliseconds")
        .replace("+00:00", "Z")
    )


SCREEN_BACKENDS = ("driftwm", "sway", "wlroots", "hyprland", "niri", "kde", "x11")


def screen_backend(env: Mapping[str, str] | None = None) -> str | None:
    """Which backend controls the user's own session, if this service does."""

    effective_env = os.environ if env is None else env
    name = effective_env.get("NOCA_SCREEN_BACKEND", "").strip()
    if name and name not in SCREEN_BACKENDS:
        raise RuntimeError(f"unknown screen backend: {name}")
    return name or None


def screen_backend_enabled(env: Mapping[str, str] | None = None) -> bool:
    """Whether this service controls the user's own session."""

    return screen_backend(env) is not None


def resolve_desktop_resource_key(
    *,
    platform_name: str | None = None,
    env: Mapping[str, str] | None = None,
) -> str | None:
    """Resolve the current process's interactive desktop identity."""

    system = platform_name or platform.system()
    effective_env = os.environ if env is None else env

    if system == "Linux":
        if screen_backend(effective_env) not in (None, "x11"):
            display = effective_env.get("WAYLAND_DISPLAY", "").strip()
            return canonical_desktop_resource_key(f"wayland:{display}") if display else None
        display = effective_env.get("DISPLAY", "").strip()
        if not display:
            return None
        return canonical_desktop_resource_key(f"x11:{display}")

    if system == "Windows":
        try:
            kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
            session_id = ctypes.c_uint(0)
            success = kernel32.ProcessIdToSessionId(
                os.getpid(), ctypes.byref(session_id)
            )
            if not success:
                return None
            return canonical_desktop_resource_key(
                f"windows-session:{int(session_id.value)}"
            )
        except (AttributeError, OSError):
            return None

    if system == "Darwin":
        session_id = effective_env.get("SECURITYSESSIONID", "").strip()
        identity = (
            f"macos-session:{session_id}"
            if session_id
            else f"macos-uid:{os.getuid()}"
        )
        return canonical_desktop_resource_key(identity)

    return None


class PhysicalInputSession:
    """Non-copyable owner-bound handle for one physical-input sequence."""

    __slots__ = (
        "_authority",
        "_state",
        "_request",
        "_cancellation",
        "_identity",
        "_native_dispatch_in_flight",
        "_released",
        "token",
    )

    def __init__(
        self,
        *,
        authority: "PhysicalInputAuthority",
        state: _DesktopState,
        request: PhysicalInputAcquire,
        cancellation: CancellationState,
        acquired_at_ns: int,
    ) -> None:
        self._authority = authority
        self._state = state
        self._request = request
        self._cancellation = cancellation
        self._identity = object()
        self._native_dispatch_in_flight = 0
        self._released = False
        self.token = PhysicalInputToken(
            token_id=f"pit_{secrets.token_urlsafe(24)}",
            desktop_resource_key=request.desktop_resource_key,
            acquired_at_monotonic_ns=acquired_at_ns,
        )

    def __copy__(self):
        raise TypeError("physical input sessions cannot be copied")

    def __deepcopy__(self, memo):
        raise TypeError("physical input sessions cannot be copied")

    @property
    def owner_id(self) -> str:
        return self._request.owner_id

    @property
    def deadline_ns(self) -> int:
        return self._request.absolute_deadline_monotonic_ns

    def checkpoint(self) -> None:
        self._authority.validate(self)
        if self._cancellation.cancelled:
            raise PhysicalInputCancelled(
                "physical input sequence was cancelled"
            )
        if self._authority.clock() >= self.deadline_ns:
            raise PhysicalInputDeadlineExceeded(
                "physical input sequence exceeded its deadline"
            )

    @contextmanager
    def native_dispatch(self):
        """Keep cleanup behind one native call and its ledger settlement."""

        self._authority.begin_native_dispatch(self)
        try:
            yield
        finally:
            self._authority.end_native_dispatch(self)

    def record_button_down(
        self,
        button: MouseButton,
        *,
        backend: str,
        release: ReleaseCallback,
    ) -> None:
        self._add_button_down(
            button,
            backend=backend,
            release=release,
            confirmed=True,
        )

    def reserve_button_down(
        self,
        button: MouseButton,
        *,
        backend: str,
        release: ReleaseCallback,
    ) -> None:
        """Reserve cleanup ownership before entering an opaque native call."""

        self._add_button_down(
            button,
            backend=backend,
            release=release,
            confirmed=False,
        )

    def _add_button_down(
        self,
        button: MouseButton,
        *,
        backend: str,
        release: ReleaseCallback,
        confirmed: bool,
    ) -> None:
        with self._state.condition:
            self._authority._validate_live_locked(self)
            if (
                not confirmed
                and self._state.native_dispatch_in_flight <= 0
            ):
                raise PhysicalInputTokenError(
                    "button reservation requires native dispatch ownership"
                )
            if any(
                item.button == button for item in self._state.held_buttons
            ):
                raise PhysicalInputTokenError(
                    f"button {button.value} is already held"
                )
            self._state.held_buttons.append(
                _HeldButton(
                    button=button,
                    backend=backend,
                    release=release,
                    owner_id=self._request.owner_id,
                    owner_identity=self._identity,
                    state=(
                        _HeldState.HELD
                        if confirmed
                        else _HeldState.PENDING
                    ),
                )
            )

    def confirm_button_down(self, button: MouseButton) -> None:
        with self._state.condition:
            self._authority._validate_locked(self)
            for item in self._state.held_buttons:
                if (
                    item.button == button
                    and item.owner_identity is self._identity
                ):
                    if item.state != _HeldState.PENDING:
                        raise PhysicalInputTokenError(
                            f"button {button.value} is not pending confirmation"
                        )
                    item.state = _HeldState.HELD
                    return
            raise PhysicalInputTokenError(
                f"button {button.value} is not reserved"
            )

    def mark_button_down_uncertain(self, button: MouseButton) -> None:
        with self._state.condition:
            self._authority._validate_locked(self)
            for item in self._state.held_buttons:
                if (
                    item.button == button
                    and item.owner_identity is self._identity
                ):
                    if item.state != _HeldState.PENDING:
                        raise PhysicalInputTokenError(
                            f"button {button.value} is not pending confirmation"
                        )
                    item.state = _HeldState.UNCERTAIN
                    return
            raise PhysicalInputTokenError(
                f"button {button.value} is not reserved"
            )

    def discard_button_down(self, button: MouseButton) -> None:
        with self._state.condition:
            self._authority._validate_locked(self)
            for index, item in enumerate(self._state.held_buttons):
                if (
                    item.button == button
                    and item.owner_identity is self._identity
                ):
                    if item.state != _HeldState.PENDING:
                        raise PhysicalInputTokenError(
                            f"button {button.value} was already confirmed"
                        )
                    self._state.held_buttons.pop(index)
                    self._state.condition.notify_all()
                    return
            raise PhysicalInputTokenError(
                f"button {button.value} is not reserved"
            )

    def record_button_up(self, button: MouseButton) -> None:
        with self._state.condition:
            self._authority._validate_locked(self)
            for index, item in enumerate(self._state.held_buttons):
                if (
                    item.button == button
                    and item.owner_identity is self._identity
                ):
                    self._state.held_buttons.pop(index)
                    self._state.condition.notify_all()
                    return
            raise PhysicalInputTokenError(
                f"button {button.value} is not owner-held"
            )

    def held_button_backend(self, button: MouseButton) -> str:
        """Return the exact backend owning an explicitly held button."""

        with self._state.condition:
            self._authority._validate_live_locked(self)
            for item in self._state.held_buttons:
                if (
                    item.button == button
                    and item.owner_identity is self._identity
                ):
                    return item.backend
            raise PhysicalInputTokenError(
                f"button {button.value} is not owner-held"
            )

    def record_key_down(
        self,
        key: str,
        *,
        backend: str,
        release: ReleaseCallback,
        modifier: bool | None = None,
        diagnostic_key: str | None = None,
    ) -> None:
        self._add_key_down(
            key,
            backend=backend,
            release=release,
            modifier=modifier,
            diagnostic_key=diagnostic_key,
            confirmed=True,
        )

    def reserve_key_down(
        self,
        key: str,
        *,
        backend: str,
        release: ReleaseCallback,
        modifier: bool | None = None,
        diagnostic_key: str | None = None,
    ) -> None:
        """Reserve cleanup ownership before entering an opaque native call."""

        self._add_key_down(
            key,
            backend=backend,
            release=release,
            modifier=modifier,
            diagnostic_key=diagnostic_key,
            confirmed=False,
        )

    def _add_key_down(
        self,
        key: str,
        *,
        backend: str,
        release: ReleaseCallback,
        modifier: bool | None,
        diagnostic_key: str | None,
        confirmed: bool,
    ) -> None:
        normalized = key.lower()
        with self._state.condition:
            self._authority._validate_live_locked(self)
            if (
                not confirmed
                and self._state.native_dispatch_in_flight <= 0
            ):
                raise PhysicalInputTokenError(
                    "key reservation requires native dispatch ownership"
                )
            if any(
                item.key == normalized for item in self._state.held_keys
            ):
                raise PhysicalInputTokenError(
                    "key is already held by this sequence"
                )
            self._state.held_keys.append(
                _HeldKey(
                    key=normalized,
                    diagnostic_key=diagnostic_key or normalized,
                    backend=backend,
                    modifier=(
                        normalized in MODIFIER_KEYS
                        if modifier is None
                        else modifier
                    ),
                    release=release,
                    owner_id=self._request.owner_id,
                    owner_identity=self._identity,
                    state=(
                        _HeldState.HELD
                        if confirmed
                        else _HeldState.PENDING
                    ),
                )
            )

    def confirm_key_down(self, key: str) -> None:
        normalized = key.lower()
        with self._state.condition:
            self._authority._validate_locked(self)
            for item in self._state.held_keys:
                if (
                    item.key == normalized
                    and item.owner_identity is self._identity
                ):
                    if item.state != _HeldState.PENDING:
                        raise PhysicalInputTokenError(
                            "key is not pending confirmation"
                        )
                    item.state = _HeldState.HELD
                    return
            raise PhysicalInputTokenError("key is not reserved")

    def mark_key_down_uncertain(self, key: str) -> None:
        normalized = key.lower()
        with self._state.condition:
            self._authority._validate_locked(self)
            for item in self._state.held_keys:
                if (
                    item.key == normalized
                    and item.owner_identity is self._identity
                ):
                    if item.state != _HeldState.PENDING:
                        raise PhysicalInputTokenError(
                            "key is not pending confirmation"
                        )
                    item.state = _HeldState.UNCERTAIN
                    return
            raise PhysicalInputTokenError("key is not reserved")

    def discard_key_down(self, key: str) -> None:
        normalized = key.lower()
        with self._state.condition:
            self._authority._validate_locked(self)
            for index, item in enumerate(self._state.held_keys):
                if (
                    item.key == normalized
                    and item.owner_identity is self._identity
                ):
                    if item.state != _HeldState.PENDING:
                        raise PhysicalInputTokenError(
                            f"key {normalized!r} was already confirmed"
                        )
                    self._state.held_keys.pop(index)
                    self._state.condition.notify_all()
                    return
            raise PhysicalInputTokenError("key is not reserved")

    def record_key_up(self, key: str) -> None:
        normalized = key.lower()
        with self._state.condition:
            self._authority._validate_locked(self)
            for index, item in enumerate(self._state.held_keys):
                if (
                    item.key == normalized
                    and item.owner_identity is self._identity
                ):
                    self._state.held_keys.pop(index)
                    self._state.condition.notify_all()
                    return
            raise PhysicalInputTokenError("key is not owner-held")

    def held_input_inventory(self) -> HeldInputInventory:
        """Return one consistent snapshot for adapter cleanup validation."""

        with self._state.condition:
            # Cleanup remains required after cancellation or deadline expiry.
            # Inventory reads therefore validate ownership/staleness without
            # requiring the session to remain dispatch-live.
            self._authority._validate_locked(self)
            buttons = tuple(
                item.button
                for item in self._state.held_buttons
                if item.owner_identity is self._identity
            )
            keys = tuple(
                item
                for item in self._state.held_keys
                if item.owner_identity is self._identity
            )
            return HeldInputInventory(
                buttons=buttons,
                non_modifier_keys=tuple(
                    item.diagnostic_key
                    for item in keys
                    if not item.modifier
                ),
                modifier_keys_reverse_order=tuple(
                    item.diagnostic_key
                    for item in reversed(keys)
                    if item.modifier
                ),
            )

    def release(
        self,
        absolute_cleanup_deadline_monotonic_ns: int | None = None,
    ) -> CleanupResult:
        if self._released:
            raise PhysicalInputTokenError(
                "physical input session was already released"
            )
        result = self._authority.release(
            self,
            absolute_cleanup_deadline_monotonic_ns=(
                absolute_cleanup_deadline_monotonic_ns
            ),
        )
        self._released = True
        return result

    def __enter__(self) -> "PhysicalInputSession":
        self.checkpoint()
        return self

    def __exit__(self, exc_type, exc, traceback) -> bool:
        self.release()
        return False


class PhysicalInputAuthority:
    """Own all physical-input serialization for this service process."""

    def __init__(
        self,
        *,
        clock: Clock = time.monotonic_ns,
    ) -> None:
        self._clock = clock
        self._registry_guard = threading.RLock()
        self._desktops: dict[str, _DesktopState] = {}
        self._shutting_down = False

    @property
    def clock(self) -> Clock:
        return self._clock

    def _state_for(self, desktop_resource_key: str) -> _DesktopState:
        with self._registry_guard:
            return self._desktops.setdefault(
                desktop_resource_key, _DesktopState()
            )

    def acquire(
        self,
        request: PhysicalInputAcquire,
        *,
        cancellation: CancellationState | None = None,
    ) -> PhysicalInputSession:
        cancellation = cancellation or CancellationState()
        state = self._state_for(request.desktop_resource_key)

        with state.condition:
            state.waiters += 1
            try:
                while state.active is not None or state.cleanup_unknown:
                    if self._shutting_down:
                        raise PhysicalInputUnavailable(
                            "physical input authority is shutting down"
                        )
                    if state.cleanup_unknown:
                        raise PhysicalInputUnavailable(
                            "unresolved held input blocks this desktop"
                        )
                    if cancellation.cancelled:
                        raise PhysicalInputCancelled(
                            "physical input acquisition was cancelled"
                        )
                    remaining_ns = (
                        request.absolute_deadline_monotonic_ns - self.clock()
                    )
                    if remaining_ns <= 0:
                        raise PhysicalInputDeadlineExceeded(
                            "physical input acquisition exceeded its deadline"
                        )
                    state.condition.wait(
                        timeout=min(
                            remaining_ns / 1_000_000_000,
                            0.05,
                        )
                    )

                if self._shutting_down:
                    raise PhysicalInputUnavailable(
                        "physical input authority is shutting down"
                    )
                if cancellation.cancelled:
                    raise PhysicalInputCancelled(
                        "physical input acquisition was cancelled"
                    )
                acquired_at = self.clock()
                if acquired_at >= request.absolute_deadline_monotonic_ns:
                    raise PhysicalInputDeadlineExceeded(
                        "physical input acquisition exceeded its deadline"
                    )
                session = PhysicalInputSession(
                    authority=self,
                    state=state,
                    request=request,
                    cancellation=cancellation,
                    acquired_at_ns=acquired_at,
                )
                state.active = session
                state.cleanup_owner_id = request.owner_id
                state.expired_owner = False
                state.cleanup_requested = False
                state.cleanup_attempted = False
                state.cleanup_released_buttons = []
                state.cleanup_released_keys = []
                state.last_cleanup = None
                return session
            finally:
                state.waiters -= 1

    def _validate_locked(self, session: PhysicalInputSession) -> None:
        if (
            session._authority is not self
            or session._state.active is not session
            or session._released
        ):
            raise PhysicalInputTokenError(
                "physical input token is stale or foreign"
            )

    def _validate_live_locked(self, session: PhysicalInputSession) -> None:
        self._validate_locked(session)
        if session._cancellation.cancelled:
            raise PhysicalInputCancelled(
                "physical input sequence was cancelled"
            )
        if self.clock() >= session.deadline_ns:
            raise PhysicalInputDeadlineExceeded(
                "physical input sequence exceeded its deadline"
            )

    def validate(self, session: PhysicalInputSession) -> None:
        with session._state.condition:
            self._validate_locked(session)

    def begin_native_dispatch(self, session: PhysicalInputSession) -> None:
        state = session._state
        with state.condition:
            self._validate_live_locked(session)
            session._native_dispatch_in_flight += 1
            state.native_dispatch_in_flight += 1
            state.condition.notify_all()

    def end_native_dispatch(self, session: PhysicalInputSession) -> None:
        state = session._state
        should_cleanup = False
        with state.condition:
            if (
                session._authority is not self
                or session._native_dispatch_in_flight <= 0
                or state.native_dispatch_in_flight <= 0
            ):
                raise PhysicalInputTokenError(
                    "native dispatch lifecycle is unbalanced"
                )
            session._native_dispatch_in_flight -= 1
            state.native_dispatch_in_flight -= 1
            should_cleanup = (
                state.native_dispatch_in_flight == 0
                and (state.cleanup_requested or state.expired_owner)
            )
            self._cleanup_result_locked(state)
            state.condition.notify_all()
        if should_cleanup:
            self._begin_cleanup(state)

    @staticmethod
    def _ordered_held_locked(state: _DesktopState) -> list[HeldInput]:
        non_modifiers = [
            item for item in state.held_keys if not item.modifier
        ]
        modifiers = [item for item in state.held_keys if item.modifier]
        return [
            *state.held_buttons,
            *non_modifiers,
            *reversed(modifiers),
        ]

    @staticmethod
    def _ordered_releasable_locked(state: _DesktopState) -> list[HeldInput]:
        return [
            item
            for item in PhysicalInputAuthority._ordered_held_locked(state)
            if item.state != _HeldState.PENDING
        ]

    @staticmethod
    def _has_in_flight_locked(state: _DesktopState) -> bool:
        return any(
            item.attempt is not None and not item.attempt.completed
            for item in PhysicalInputAuthority._ordered_releasable_locked(
                state
            )
        )

    @staticmethod
    def _cleanup_result_locked(state: _DesktopState) -> CleanupResult:
        unresolved = bool(state.held_buttons or state.held_keys)
        release_in_flight = (
            state.cleanup_running
            or PhysicalInputAuthority._has_in_flight_locked(state)
        )
        native_in_flight = state.native_dispatch_in_flight > 0
        expired_owner_active = (
            state.expired_owner and state.active is not None
        )
        released_buttons = list(state.cleanup_released_buttons)
        released_keys = list(state.cleanup_released_keys)

        if (
            not state.cleanup_attempted
            and not unresolved
            and not native_in_flight
            and not expired_owner_active
        ):
            result = CleanupResult(
                status=CleanupStatus.NOT_NEEDED,
                released_buttons=[],
                released_keys=[],
                attempted=False,
            )
        else:
            outcomes = [
                item.attempt.outcome
                for item in PhysicalInputAuthority._ordered_releasable_locked(
                    state
                )
                if item.attempt is not None and item.attempt.completed
            ]
            if native_in_flight:
                status = CleanupStatus.UNKNOWN
                error_category = "native_call_in_flight"
            elif expired_owner_active:
                status = CleanupStatus.UNKNOWN
                error_category = "owner_did_not_quiesce"
            elif not unresolved:
                status = CleanupStatus.COMPLETED
                error_category = None
            elif released_buttons or released_keys:
                status = CleanupStatus.PARTIAL
                error_category = "release_incomplete"
            elif release_in_flight:
                status = CleanupStatus.UNKNOWN
                error_category = "release_in_flight"
            elif any(outcome is None for outcome in outcomes):
                status = CleanupStatus.UNKNOWN
                error_category = "release_unknown"
            elif any(outcome is False for outcome in outcomes):
                status = CleanupStatus.FAILED
                error_category = "release_failed"
            else:
                status = CleanupStatus.UNKNOWN
                error_category = "release_unknown"
            values: dict[str, object] = {
                "status": status,
                "released_buttons": released_buttons,
                "released_keys": released_keys,
                "attempted": True,
                "completed_at": _utc_timestamp(),
            }
            if error_category is not None:
                values["error_category"] = error_category
            result = CleanupResult(**values)

        state.cleanup_unknown = unresolved or expired_owner_active or (
            native_in_flight
            and (
                state.cleanup_requested
                or state.expired_owner
                or state.active is None
            )
        )
        if (
            not state.cleanup_unknown
            and not native_in_flight
            and state.active is None
        ):
            state.cleanup_owner_id = None
        state.last_cleanup = result
        return result

    @staticmethod
    def _run_release_callback(
        state: _DesktopState,
        item: HeldInput,
        attempt: _ReleaseAttempt,
    ) -> None:
        try:
            outcome = item.release()
        except Exception:
            outcome = None
        with state.condition:
            attempt.outcome = outcome
            attempt.completed = True
            if outcome is True:
                if isinstance(item, _HeldButton):
                    if item in state.held_buttons:
                        state.held_buttons.remove(item)
                        state.cleanup_released_buttons.append(item.button)
                elif item in state.held_keys:
                    state.held_keys.remove(item)
                    state.cleanup_released_keys.append(
                        item.diagnostic_key
                    )
            PhysicalInputAuthority._cleanup_result_locked(state)
            attempt.done.set()
            state.condition.notify_all()

    @staticmethod
    def _run_cleanup_coordinator(
        state: _DesktopState,
        ordered_items: tuple[HeldInput, ...],
    ) -> None:
        for item in ordered_items:
            with state.condition:
                current_items = (
                    PhysicalInputAuthority._ordered_releasable_locked(state)
                )
                if item not in current_items:
                    continue
                if item.attempt is not None and not item.attempt.completed:
                    attempt = item.attempt
                else:
                    attempt = _ReleaseAttempt()
                    item.attempt = attempt
                    worker = threading.Thread(
                        target=PhysicalInputAuthority._run_release_callback,
                        args=(state, item, attempt),
                        name="physical-input-release",
                        daemon=True,
                    )
                    worker.start()
            attempt.done.wait()

        with state.condition:
            state.cleanup_running = False
            state.cleanup_requested = False
            PhysicalInputAuthority._cleanup_result_locked(state)
            state.condition.notify_all()

    def _begin_cleanup(self, state: _DesktopState) -> None:
        with state.condition:
            state.cleanup_requested = True
            if state.cleanup_running:
                return
            if state.native_dispatch_in_flight > 0:
                self._cleanup_result_locked(state)
                state.condition.notify_all()
                return
            ordered = tuple(
                item
                for item in self._ordered_releasable_locked(state)
                if item.attempt is None or item.attempt.completed
            )
            if not ordered:
                state.cleanup_requested = False
                self._cleanup_result_locked(state)
                return
            state.cleanup_attempted = True
            state.cleanup_running = True
            state.cleanup_unknown = True
            coordinator = threading.Thread(
                target=self._run_cleanup_coordinator,
                args=(state, ordered),
                name="physical-input-cleanup",
                daemon=True,
            )
            coordinator.start()

    def _wait_for_cleanup(
        self,
        state: _DesktopState,
        absolute_deadline_monotonic_ns: int,
        *,
        real_deadline_ns: int | None = None,
    ) -> CleanupResult:
        if real_deadline_ns is None:
            remaining_ns = max(
                0, absolute_deadline_monotonic_ns - self.clock()
            )
            real_deadline_ns = time.monotonic_ns() + remaining_ns
        with state.condition:
            while (
                state.cleanup_running
                or self._has_in_flight_locked(state)
                or (
                    state.native_dispatch_in_flight > 0
                    and (
                        state.cleanup_requested
                        or state.expired_owner
                        or state.active is None
                    )
                )
            ):
                authority_remaining_ns = (
                    absolute_deadline_monotonic_ns - self.clock()
                )
                real_remaining_ns = real_deadline_ns - time.monotonic_ns()
                remaining_ns = min(
                    authority_remaining_ns,
                    real_remaining_ns,
                )
                if remaining_ns <= 0:
                    break
                state.condition.wait(
                    timeout=min(remaining_ns / 1_000_000_000, 0.05)
                )
            return self._cleanup_result_locked(state)

    def release(
        self,
        session: PhysicalInputSession,
        *,
        absolute_cleanup_deadline_monotonic_ns: int | None = None,
    ) -> CleanupResult:
        state = session._state
        with state.condition:
            self._validate_locked(session)
            state.active = None
            state.expired_owner = False
            state.cleanup_requested = True
            state.cleanup_unknown = bool(
                state.held_buttons
                or state.held_keys
                or state.native_dispatch_in_flight
            )
            state.condition.notify_all()
        deadline = (
            absolute_cleanup_deadline_monotonic_ns
            if absolute_cleanup_deadline_monotonic_ns is not None
            else self.clock() + DEFAULT_CLEANUP_TIMEOUT_NS
        )
        self._begin_cleanup(state)
        return self._wait_for_cleanup(state, deadline)

    def retry_cleanup(self) -> list[CleanupResult]:
        results: list[CleanupResult] = []
        with self._registry_guard:
            states = tuple(self._desktops.values())

        for state in states:
            should_cleanup = False
            with state.condition:
                active = state.active
                if (
                    active is not None
                    and self.clock() >= active.deadline_ns
                ):
                    state.expired_owner = True
                    state.cleanup_requested = True
                    active._cancellation.cancel()
                    should_cleanup = True
                    state.condition.notify_all()
                elif state.active is None and (
                    state.cleanup_unknown
                    or state.held_buttons
                    or state.held_keys
                ):
                    should_cleanup = True
                elif state.expired_owner:
                    state.cleanup_requested = True
                    should_cleanup = True
            if not should_cleanup:
                continue
            self._begin_cleanup(state)
            deadline = self.clock() + CLEANUP_RETRY_WAIT_NS
            result = self._wait_for_cleanup(state, deadline)
            with state.condition:
                if state.expired_owner and state.active is not None:
                    error_category = (
                        "native_call_in_flight"
                        if state.native_dispatch_in_flight > 0
                        else "owner_did_not_quiesce"
                    )
                    result = CleanupResult(
                        status=CleanupStatus.UNKNOWN,
                        released_buttons=list(
                            state.cleanup_released_buttons
                        ),
                        released_keys=list(state.cleanup_released_keys),
                        attempted=True,
                        completed_at=_utc_timestamp(),
                        error_category=error_category,
                    )
                    state.last_cleanup = result
            results.append(result)
        return results

    def status(self) -> dict[str, object]:
        with self._registry_guard:
            states = tuple(self._desktops.values())
            shutting_down = self._shutting_down
        locked = False
        waiters = 0
        held_keys = 0
        held_buttons = 0
        native_dispatch_in_flight = 0
        cleanup_unknown = False
        cleanup_running = False
        expired_owner_present = False
        tracked_owner_ids: set[str] = set()
        for state in states:
            with state.condition:
                locked = locked or state.active is not None
                waiters += state.waiters
                held_keys += len(state.held_keys)
                held_buttons += len(state.held_buttons)
                native_dispatch_in_flight += (
                    state.native_dispatch_in_flight
                )
                cleanup_unknown = (
                    cleanup_unknown or state.cleanup_unknown
                )
                cleanup_running = cleanup_running or state.cleanup_running
                expired_owner_present = (
                    expired_owner_present or state.expired_owner
                )
                if state.active is not None:
                    tracked_owner_ids.add(state.active.owner_id)
                if state.cleanup_owner_id is not None:
                    tracked_owner_ids.add(state.cleanup_owner_id)
                tracked_owner_ids.update(
                    item.owner_id for item in state.held_buttons
                )
                tracked_owner_ids.update(item.owner_id for item in state.held_keys)
        return {
            "locked": locked,
            "queue_depth": waiters,
            "owner_present": locked,
            "held_key_count": held_keys,
            "held_button_count": held_buttons,
            "native_dispatch_in_flight": native_dispatch_in_flight,
            "cleanup_unknown": cleanup_unknown,
            "cleanup_running": cleanup_running,
            "expired_owner_present": expired_owner_present,
            "tracked_owner_count": len(tracked_owner_ids),
            "shutting_down": shutting_down,
            "ready": (
                not shutting_down
                and not cleanup_unknown
                and not cleanup_running
                and not expired_owner_present
                and native_dispatch_in_flight == 0
                and held_keys == 0
                and held_buttons == 0
            ),
        }

    def startup(self) -> None:
        with self._registry_guard:
            if any(
                state.active is not None
                or state.cleanup_unknown
                or state.expired_owner
                or state.held_buttons
                or state.held_keys
                or state.native_dispatch_in_flight
                for state in self._desktops.values()
            ):
                raise PhysicalInputUnavailable(
                    "physical input cannot start with unresolved ownership"
                )
            self._shutting_down = False

    def shutdown(
        self,
        absolute_deadline_monotonic_ns: int,
    ) -> list[CleanupResult]:
        with self._registry_guard:
            self._shutting_down = True
            states = tuple(self._desktops.values())

        remaining_ns = max(
            0, absolute_deadline_monotonic_ns - self.clock()
        )
        real_deadline_ns = time.monotonic_ns() + remaining_ns

        for state in states:
            with state.condition:
                if state.active is not None:
                    state.expired_owner = True
                    state.cleanup_requested = True
                    state.active._cancellation.cancel()
                state.condition.notify_all()
            self._begin_cleanup(state)

        for state in states:
            with state.condition:
                while state.active is not None:
                    authority_remaining_ns = (
                        absolute_deadline_monotonic_ns - self.clock()
                    )
                    real_remaining_ns = (
                        real_deadline_ns - time.monotonic_ns()
                    )
                    remaining_ns = min(
                        authority_remaining_ns,
                        real_remaining_ns,
                    )
                    if remaining_ns <= 0:
                        break
                    state.condition.wait(
                        timeout=min(
                            remaining_ns / 1_000_000_000,
                            0.05,
                        )
                    )

        results: list[CleanupResult] = []
        for state in states:
            self._begin_cleanup(state)
            result = self._wait_for_cleanup(
                state,
                absolute_deadline_monotonic_ns,
                real_deadline_ns=real_deadline_ns,
            )
            with state.condition:
                if state.active is not None:
                    error_category = (
                        "native_call_in_flight"
                        if state.native_dispatch_in_flight > 0
                        else "owner_did_not_quiesce"
                    )
                    result = CleanupResult(
                        status=CleanupStatus.UNKNOWN,
                        released_buttons=list(
                            state.cleanup_released_buttons
                        ),
                        released_keys=list(state.cleanup_released_keys),
                        attempted=True,
                        completed_at=_utc_timestamp(),
                        error_category=error_category,
                    )
                    state.cleanup_unknown = bool(
                        state.held_buttons
                        or state.held_keys
                        or state.native_dispatch_in_flight
                    )
                    state.last_cleanup = result
                if (
                    result.status != CleanupStatus.NOT_NEEDED
                    or state.active is not None
                ):
                    results.append(result)
        return results


physical_input_authority = PhysicalInputAuthority()
