# What ends a stuck encode

An ffmpeg that has stopped doing anything is ended and its job fails, which gives the worker back. An
encode is never ended for how long it takes: there is no total limit. Some cases still hold a worker;
they are listed under [What is not ended](#what-is-not-ended).

## The known cause

libx265 now and then never finishes an encode. At the very end, a frame thread can go to sleep just
after the signal that no more frames are coming, and nothing wakes it again. Every thread is then
asleep, a frame or so short of the end. It can happen once per encode, however long the film, and
only with more than one frame thread. The pinned ffmpeg has it, and so do newer builds, though there
it was only forced, on the newest one with an added delay, and never seen in more than ten thousand
plain encodes. How often it strikes depends on the machine: with the pinned ffmpeg, about one in 500
encodes of a 2 second clip in one setting, and none in several thousand in others.

`x265_cpus: 3` (or `2` or `1`) avoids it: libx265 then uses a pool of that many worker threads, with
one frame thread on top. One frame thread alone cost about 5% more time on a 4-core machine and made the file
0.3% smaller, at the same SSIM (a synthetic 5 second 1080p clip). On a machine with many cores the
key costs far more, because the rest of them stay idle. holdfast does not set it for you.

The key covers every libx265 encode that `run` and `serve` make: the jobs, and the
[two probe encodes of each start](#probe). It does not cover a `holdfast worker`. libx265 sizes itself
there ([design/nodes.md](design/nodes.md#leasable)), so an encode on a node can still get stuck.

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
| the output's mount does not answer | nothing; that time is not counted |
| the source's mount does not answer, the output is elsewhere (`scratch_dir`) | nothing, until it answers |
| a suspended machine, a stopped or frozen process | nothing; that time is not counted |

So the limit rests on the one phase in which nothing moves and the clock runs: a source on a mount
that does not answer, with the output on another. Thirty minutes is far above a server's restart and
still gives the worker back the same hour. A source that is away for longer fails the job as
`transient`, and the file is tried again. There is no configuration key: a slow machine does not need
a higher limit, because the limit does not measure speed.

Time is not counted while the process is stopped (`SIGSTOP`, a debugger), and one look never counts
for more than ten seconds, so neither a suspended machine nor a frozen container adds to it.

<a id="probe"></a>

## The probe at start

Every start encodes two tiny clips with each encoder it will use
([design/hardware.md](design/hardware.md#probe)). These encodes are watched in the same way, with a
limit of **one minute**. The clip is two small frames in the temporary directory, so no library mount
that is away for a while can hold it up, and a healthy libx265 probe takes a few seconds.

A probe that is ended counts as failed at its bit depth. Where the encoder works at the other depth
the start goes on, and a record names the reason: at `warn` for a software encoder, whose jobs run
at both depths all the same, and in the `hardware: encoder probed` line for a hardware one. Where it
works at neither, it is treated like any encoder that does not work on this host.

<a id="what-is-not-ended"></a>

## What is not ended

- **An encode whose output cannot be looked at.** By default the working file lies beside the source,
  so when that mount stops answering, the size of the output is unknown and nothing is concluded from
  it. The 30 minutes start again when the mount answers. A mount that does answer, but takes more than
  a second for it, has the same effect: each late look starts the 30 minutes again, so a real stall
  there may never be ended.
- **An ffmpeg whose `/proc` entry cannot be read.** One `warn` record says that it cannot be watched.
- **An ffmpeg that is stuck but keeps a CPU busy.** From outside it is the same as a very slow encode,
  and ending a healthy one is the worse mistake.
- **A process in an uninterruptible wait in the kernel.** It is sent the signals and
  holds its worker until the kernel lets go of it.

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
