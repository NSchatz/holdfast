# What ends a stuck encode

An ffmpeg that has stopped doing anything is ended and its job fails, so it cannot keep a worker
for ever. An encode is never ended for how long it takes: there is no total limit.

## When an encode is stuck

`internal/procwatch` looks at every encode's ffmpeg, and the processes below it, every five
seconds. It is stuck when **none** of these has moved for **30 minutes**:

| What is looked at | Counts as moving |
|---|---|
| the position ffmpeg reports | any change |
| the size of the output file | any change |
| CPU time | 18 seconds of it since anything last moved, 1% of one core |
| bytes read and written | 16 MiB since anything last moved |

The last two have a floor because a stuck ffmpeg still wakes to repeat its progress report.

A healthy encode's position can stand still for a long time. Each such phase moves something else:

| Phase | What still moves |
|---|---|
| first frames, a long lookahead, a slow preset at 4K on a weak CPU | CPU time |
| the encoder's last frames at the end of the file | CPU time |
| `+faststart` rewriting the whole output | bytes read and written |
| a large attachment or subtitle stream | the output, or bytes read and written |
| a disk spinning up | nothing, for seconds |
| a network mount that does not answer | nothing, until it answers |
| a suspended machine, a stopped or frozen process | nothing; that time is not counted |

So the limit rests on the one phase in which nothing moves and the clock runs: a mount that does
not answer. Thirty minutes is far above a server's restart and still gives the worker back the same
hour. A mount that is away for longer fails the job as `transient`, and the file is tried again.
There is no configuration key: a slow machine does not need a higher limit, because the limit does
not measure speed.

Time is not counted while the process is stopped (`SIGSTOP`, a debugger), and one look never counts
for more than ten seconds, so neither a suspended machine nor a frozen container adds to it. Where
`/proc` cannot be read nothing is ended.

An ffmpeg that is stuck but keeps a CPU busy is **not** ended: from outside it is the same as a very
slow encode, and ending a healthy one is the worse mistake.

## What happens then

ffmpeg and every process below it get `SIGTERM`, and `SIGKILL` five seconds later. A process that
left ffmpeg's tree and still holds one of its pipes is waited for five seconds and no longer.

The job is recorded `failed` at the `encode` gate, failure class `transient`, with a reason that
begins `ffmpeg encode: stalled: for 30m0s it reported no progress`, and one `warn` record
`FAIL (encode stalled, source untouched)` gives the file and the time. That holds even where ffmpeg
exits 0 when it is asked to stop. The working file is removed, the source is not touched, and
`max_failures` decides whether the file is tried again. With `hw_fallback: software` a stalled
hardware encode is retried in software, as any failed one is.

The watch never cancels the job's own context, so stopping the daemon is still an interruption and
not a failure. A worker node watches its own encodes in the same way and reports `encode_failed`
to the server; its own log carries the reason.
