# One way to turn NOCA off

**Why:** the user must be able to know that NOCA neither listens nor can touch the screen,
without remembering commands. Today `voice off` starts the private desktop again, "stop"
only ends a task, and a full stop takes three commands in order.

## Design (approved 2026-12-23)

- `noca off`, without arguments: take screen control away, stop voice and its mascot, stop
  the services of local targets without starting the private desktop, stop the gateway.
  It goes on when a step fails, says what is still running and then exits with an error.
  Running it twice is fine. Sandboxes, settings and logins stay.
- "Turn off NOCA" in the application launcher runs it and shows the result as a notification.
- "Hey Noca, turn off" says goodbye and does the same. Only the whole phrase counts.
- It ends by printing how to turn NOCA on again.

**Not touched:** Docker (shared, needs root), the separate `desktop` VM, GitHub.
**Anti-goal:** claiming that NOCA is off while something still runs.

## Approaches

1. **In `noca` itself (picked):** no restart of the private desktop, and voice can use it.
2. A wrapper script: quicker, but restarts the private desktop for a moment, and the spoken
   phrase would not fit cleanly.
