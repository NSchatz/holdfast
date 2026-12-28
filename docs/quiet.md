# A quiet moment to stop in

Stopping `holdfast serve` is always safe: the encode at work is thrown away and its source is not
touched. It can still cost hours of encoding, and a kill just after a swap can leave an original with
[no undo record](undo.md#an-earlier-original-is-still-held). `SIGUSR1` asks for a moment in which a stop
interrupts nothing. It needs no control token and no setting.

```bash
docker exec holdfast holdfast quiet      # outside a container: holdfast quiet --pid <pid of serve>
```

What `serve` then does:

1. It takes no new file: not from a scan, a request, a webhook or a watch. The health sweep starts no new
   decode.
2. The files at work go all the way: the encode, every gate, the swap and its row in the ledger. That can
   take hours, longer still while [a play holds a swap](post-swap-hook.md). It has no limit: a gate that hangs
   keeps the old name for good, so whatever waits for the new one needs a limit of its own.
3. When no scan runs and no file is at work, it logs `quiet: ...` and changes its process name from
   `holdfast` to `holdfast-quiet`. From here a stop interrupts nothing.
4. It stays so for 2 hours. Then it takes its own name back, waits one more minute, and starts a scan. If that
   scan is refused (`max_load`, a run window, a pause), the next one is the one after `scan_interval_sec`.

A program that stops holdfast looks for that name: `cat /proc/<pid>/comm`, or
`docker top holdfast -o pid,comm`. As long as a process is called `holdfast`, one is at work: the other
commands (`run`, `restore`, `worker`, ...) never change their name.

- **It only delays.** Nothing else about a file changes: the same settings, `dry_run` included, the same
  gates, the same swap.
- **Nothing is stored.** Any start of holdfast ends it and begins as usual, after a crash too.
- Another signal meanwhile changes nothing, so asking again is harmless. In the last minute, after its own
  name is back, it makes it quiet for 2 hours again.
- A [pause](commands.md#serve) is apart from it: `POST /api/resume` does not end the 2 hours, and a pause
  outlasts them. `GET /api/summary` says `paused` for both.
- A health sweep's decode may still run. It only reads, and the next start checks that file again.
- A signal in the first moments of a start, before `serve listening` is in the log, may be lost. Ask again.
- `run` and `worker` have no quiet stretch and ignore the signal; `holdfast quiet` sends them none. v0.7.2 and
  older do not know the command and say so.

**Do not send the signal with `docker kill --signal=USR1`.** Docker notes any `docker kill` as a stop by hand, and a
container with `restart: unless-stopped` is then not started again after a crash or a reboot
([moby, `killWithSignal`](https://github.com/moby/moby/blob/v28.5.0/daemon/kill.go)).
