# The swap

The one irreversible thing holdfast does, and the argument behind the rule
the [design index](README.md) states. This document is that argument's single home: the [design index](README.md)
names the invariant and links here rather than restating it.

## The invariant

<a id="swap-invariant"></a>

**No source is mutated until a replacement has passed every gate.** The gates are
correct codec, duration, packet and timestamp parity, strictly-smaller output, per-type
stream-count parity, full decode-integrity, and VMAF. The encode goes to a
same-directory temp, and the swap itself is the only filesystem mutation there
is: an atomic same-filesystem rename(2) out of that temp onto the source. The
alternative, replacing first and checking afterwards, loses the original whenever the
check fails ([Tdarr #1478](https://github.com/HaveAGitGat/Tdarr/issues/1478)).

The output fidelity gate joins them by addition: the replacement must carry the bit depth,
chroma subsampling, colour tags and HDR10 static metadata its encode plan declares
([encode-plan](encode-plan.md#fidelity)).

The crop gate joins them by addition on a job that crops: the replacement must be the size its
plan declares, and the area the crop removed from the source must be black on every frame
([crop](crop.md#crop-gate)).

The chapter-parity gate joins them by addition: the replacement must carry the source's
chapter table ([chapter parity](#chapter-parity)).

The timing-parity check joins them by addition, as the second half of the length gate: the
replacement's video must be presented at the source's times, frame for frame
([timing parity](#timing-parity)).

The copied-track check joins them by addition, as the second half of the stream-count parity: every
audio and subtitle track the job copied must be the source's own, packet for packet
([copied tracks](#copied-tracks)).

The playability gate joins them by addition on every encode: the replacement must decode from a
cold start at a sample of its keyframes, and segment by segment, the way players and media
servers start it ([playability](#playability)).

Any gate failure discards the temp and leaves the source byte-for-byte intact.
There is no half-written state left behind to clean up, and no moment at which the
source is gone and the replacement is not yet in place.

The rename is made durable rather than merely atomic. A rename is atomic for a
concurrent reader, but POSIX does not make it persistent until the containing
directory has been flushed, so a power loss an instant after the call returns can
still lose it, and where the source had already been removed that leaves a
directory entry pointing at nothing. holdfast therefore flushes the encode before
the rename and fsyncs the parent directory after it, which is the POSIX
durable-rename recipe; when that directory fsync fails the source is kept, never
removed under a rename nothing has proved. True power-loss survival is filesystem-
and hardware-dependent and is untestable in CI without a power-cut harness, so
this is the portable discipline, documented as such, and not an absolute
guarantee.

## Chapter parity

<a id="chapter-parity"></a>

Chapters are container metadata: not a stream, so the intended-stream check cannot count them,
and not pictures, so the decode and perceptual gates cannot score them. An output whose chapters
were dropped, moved or pushed past its end passes every other gate. The chapter-parity gate
(`internal/chapters`, gate label `chapters`) runs after the intended-stream check, on every job
including a remux, and refuses the output unless:

- it carries the same number of chapters as the source, with the same titles, in the same order;
- each chapter starts and ends within **100 ms** of the source's, both read as positions into the
  file (the chapter time less the file's `start_time`, the position a player shows, and the one
  ffmpeg keeps when it rebases a copy to start at 0);
- every chapter the source places inside its own duration starts before the output's end and
  ends no later than the output's end plus 100 ms plus `duration_tolerance_sec` (the drift the
  length gate already accepted between the two files).

The tolerance is 100 ms because an encode copies chapters and never re-times them. The only
differences a faithful copy carries are the rounding of a rescale between time bases (Matroska
stores nanoseconds, ffmpeg's MP4 muxer milliseconds: at most 1 ms) and a move of the first
presented timestamp by an encoder delay or a frame reordering (two frames at 23.976 fps is
83 ms). A crop, a scale or a deinterlace changes no timestamp. 100 ms is still far below what a
viewer can see: a chapter seek lands on the keyframe before it, usually seconds away.

A chapter table either file reports that cannot be read is refused: an unknown table is not an
empty one. A refusal is deterministic, since the same source, configuration and ffmpeg build
write the same table, and the source is kept.

**A source whose own table is malformed** (a chapter past its own end, ending before it starts,
or overlapping or out of order with the one before it) is not refused for it, and is not
skipped. The gate's question is whether the encode damaged what was there, and an output that
reproduces the source's table exactly has not; refusing it would keep a file whose table is just
as broken and make it unencodable for a defect the swap neither causes nor changes. Parity is
still enforced chapter by chapter, and only the in-duration check is waived, and only for a
chapter the source itself places outside its duration; each defect is logged as a warning naming
the file. Where the source's duration is unknown nothing is waived. This is the case
[issue #200](https://github.com/NSchatz/holdfast/issues/200) met: the swapped file's table had
three chapters starting after its end, and
[the re-acquired source carries the same table](https://github.com/NSchatz/holdfast/issues/200#issuecomment-6730994015),
copied faithfully. That swap passes this gate.

The encode takes chapters from the source. A single-input command line has nowhere else to take
them from; the one command line with a second input (a converted Dolby Vision profile 7 stream,
`1:v:0`) names the source explicitly with `-map_chapters 0`.

## Timing parity

<a id="timing-parity"></a>

An encode that keeps every frame but moves when frames are shown passes every other gate. The
duration and packet counts are the source's, the output decodes cleanly from its first frame to its
last, and the perceptual gate compares frame by frame without asking when each is shown. That is
what a variable-frame-rate source looked like after an encode that rounded its timestamps onto one
rate: frames presented off their times, and runs of two frames presented at the same instant
([the encode's timestamps](encode-plan.md#timestamps)). The timing-parity check
(`internal/timing`, under the length gate's label `length`) runs after the output fidelity gate and
before the decode-integrity gate, on every job including a remux. It reads each file's first
video stream that is not an attached picture (`V:0`, the stream the playability gate lists too) as
the frames a decoder shows of it (below), and refuses the output unless:

- it shows as many frames as the source shows: an encode makes one frame of each;
- no more of its frames are presented at the same instant as the frame before them than the
  source's are: a faithful encode adds none, and reproduces any a source carries itself (a remux
  copies them; a re-encode keeps them);
- each frame, taken in presentation order and read as a position from its file's own first frame,
  is presented within **one tick of the coarser of the two time bases** of the source's frame at
  the same place.

Positions are read from each file's first frame because an encode may move the whole timeline:
ffmpeg rebases a copy to start at 0 and a muxer may delay it, and a constant move changes nothing a
viewer sees. A constant move against the other streams is not this check's question.

The tolerance is one tick because a faithful encode moves no timestamp: it rescales each one from
the source's time base into the output's, and the only difference that can leave is the rounding of
that rescale - at most half a tick of the coarser base at a frame and half again at the first frame
its position is read from (1 ms in Matroska, 1/90000 s in MPEG-TS). Measured with the pinned build
on a 24, then 60, then 30 fps source, holdfast's command line lands every frame on the source's
exact tick written back into Matroska, MP4, MOV, FLV and WebM, and within the tolerance written
from one container into another, MPEG-TS, M2TS, AVI and WMV among them; the same command line
without its encoder time base is refused in every one (`internal/engine/timing_test.go`). Half a
source frame, the other bound considered, is too loose for the class the check exists for: an
encoder that rounds a 24 fps stretch onto a 30 fps grid moves frames by up to 16.7 ms, under half a
24 fps frame (20.8 ms), and no two of them collide. The comparison is exact, in integers, so a
frame exactly one tick off passes and one a finer tick further does not.

A source timed by decode timestamps alone (AVI, ASF) stores each frame's exact slot, so the only
rounding is the output's: its tolerance is one tick of the output's base, and none at all where
that tick is as long as the source's shortest frame. An AVI at 1/25 written back into AVI has a
tick of a whole frame, where one tick of tolerance would pass a frame dropped and another padded;
there the slots must be the same.

The cost is one ffprobe packet listing of each file: every packet of that video stream with
its timestamps, and the stream's time base, read by demuxing and never by decoding. It reads each
file once more end to end, which is why it runs after the gates that cost a header read and before
the full decode. Both are the listings the copied tracks are compared by, and the output's is the
one the playability gate reads too ([one listing](#one-listing)). Only where the counts differ, or a packet carries no timestamp, does it pay one
ffprobe more, which decodes the source's first packets and nothing past them (below).

Which frames a decoder shows. A packet the demuxer flags to discard is decoded and never shown -
an MP4 cut between keyframes keeps, behind an edit list, the packets it needs from the keyframe
before the cut and flags them - so it is not counted. Every other timed packet is a frame, except
where a decoder starting at the stream's first packet drops some: the packets before its first
keyframe in file order (a stream cut between keyframes), and an open GOP's or an HEVC CRA's leading
pictures, which reference pictures before the keyframe. Which ones it drops a packet listing cannot
say: a closed GOP's leading B-frames (a DVD title's first GOP) and an HEVC IDR's RADL pictures are
also presented before their keyframe, and a decoder shows them. So where the output shows a
different number of frames than the source has packets to show, or where any packet the source
shows carries no timestamp at all (an untimed packet is never counted on the listing's word), the
source's start is decoded: its packets up to its first keyframe and 48 after it (room for the most
leading pictures a GOP carries, the pictures they reference and the decoder's reordering delay, at
most 16 each), in one ffprobe that reads nothing past them (`-read_intervals %+#<n>`,
`frame=best_effort_timestamp`). The frames that decode shows, timed as the decoder times them, and
the rest of the source's packets are what the source shows, and the output must show exactly as
many. A source timed by decode timestamps alone keeps them: the decode must show that a decoder
drops exactly the packets before its first keyframe, and the rest are compared from that keyframe
on, frame for frame (below); a decoder dropping any other number is refused.

Measured with the pinned build: an MP4 cut mid-GOP, H.264 starting at an open GOP's I-frame, MPEG-2
starting at an open GOP, HEVC starting at a CRA, and a transport stream cut mid-GOP with its leading
packets copied are each encoded and pass, every frame on what a player shows
(`TestTiming_ASourceWhoseFirstPacketsADecoderCannotShowIsNotRefused`); an MPEG-2 stream starting at a
closed GOP's leading B-frames and an HEVC segment starting at an IDR with RADL pictures pass a
faithful encode and refuse one two frames short, at its start or at its end
(`TestTiming_LeadingPicturesADecoderShowsAreNotAllowedFor`); an H.264 AVI cut between keyframes
passes a faithful encode and refuses one drifting 4 ms a frame or with 20 frames dropped mid-film
and 20 padded at its end (`TestTiming_ADecodeTimedSourceCutBetweenKeyframesIsHeldFrameForFrame`);
and a Matroska cut whose untimed leading pictures a decoder drops refuses an output padded with
two frames, one whose untimed leading pictures it shows an output missing them and padded
(`TestTiming_UntimedPacketsAreCountedByTheDecoder`). A frame a decoder drops in the middle of a
film, a damaged frame it conceals by dropping, is past the decoded start, and the source is
refused, kept as it is: a count the source's shown frames do not account for is not guessed at.

How each frame is timed, and what of it is checkable:

- every shown packet carries a presentation timestamp: those are its times, compared frame for frame;
- otherwise every packet carries a decode timestamp: AVI, which times each frame by its chunk's
  slot, ASF (WMV), which times it by a send time, and an MPEG-4 Part 2 stream whose B-frames
  carry no presentation timestamp. The decode timestamps are read instead. An output read this
  way is compared as it stands. A source read this way is shown by a decoder at its decode
  timestamps moved along by its reordering delay - the frame shown i-th at the decode timestamp
  of packet i+d, d being how many frames the decoder holds back (measured with the pinned build:
  an H.264 AVI with two B-frames is shown at dts[i+2], an MPEG-4 Part 2 one at dts[i+1]). The
  delay is not in a packet listing, so each d from 0 to 16 (the most H.264 and HEVC reorder) is
  tried, never one that leaves out more frames than it compares, and the output must match one
  of them exactly. The last d frames a decoder times by repeating its last frame's duration
  (`video_duration_estimate`, `fftools/ffmpeg_dec.c` at 5d4d3bdc61); each must follow the frame
  before it by no more than the source's longest interval among its last d+1, plus the tolerance;
- otherwise some packets carry no timestamp of either kind: a raw elementary stream (`.h264`),
  which stores frames and no times and which ffmpeg times at one guessed rate as it reads it, a
  leading picture Matroska stores before zero and reads back with none, or a stream timed only in
  part. The source's start is decoded (above). A source none of whose shown frames carries a time
  is held to what is checkable, the count and an output that never presents two frames at once,
  and is not refused for what it does not carry. A source that shows a frame with no time beside
  frames with one is refused: where that frame is shown cannot be read, and ffmpeg, given no time
  for it, places it on another frame's instant. An untimed packet a decoder drops is no frame and
  changes nothing. An output with an untimed frame is refused: an output whose frames cannot be
  placed in time cannot be shown to carry the source's;
- a listing that cannot be read at all - no time base, a line or a value the reader does not know -
  is refused, never read as a match. The lines ffprobe adds beside the stream - a transport
  stream's programs, and the stream group an MP4 or MOV links its video to a timecode track with
  (a Matroska file carrying a timecode tag gets one when it is written into MP4) - are skipped.

What a packet listing cannot show is which picture is shown at each time: an output carrying the
source's times in another order of pictures is the perceptual gate's to see, since it compares
pictures. And where the coarser time base is a whole frame - an AVI at the film's own rate - a
frame moved by one slot is within the tolerance; a collapse still shows as two frames on one slot.

A mismatch is deterministic: the same source, configuration and ffmpeg build time the same frames
the same way. A listing ffprobe never produced (it could not run, was killed, or failed) is
transient. The source is kept either way.

What it refuses that no earlier gate did, and that a faithful encode can also produce, each with
the source kept and both counts or both times named: a source whose decoder drops a damaged frame
mid-film, or whose fields are stored as separate packets, each of which comes out with fewer frames
than the source shows; a variable-frame-rate source with B-frames in AVI written back into AVI,
whose frames the AVI muxer re-slots at the rate changes; libsvtav1 written into AVI from an AVI
source, whose hidden frames shift the output's slots by two; and a Matroska source whose shown
leading pictures (an IDR's RADL pictures) were stored before zero, which ffmpeg, given no time for
them, places on the instants of the frames after them. That is the fail-safe direction.

### One listing of each file

<a id="one-listing"></a>

The timing check, the copied-track check, the closed-GOP check and the playability gate's cold
starts all read the output's packets, and the first two read the source's. One ffprobe run over each
file answers all of them (`packetListing`, `internal/engine/verify.go`): one read of the whole file,
not one each. What is shared is the run and never a verdict:

- each side reads ffprobe's lines itself, as they stream, with the reader it had when the run was
  its own (`probe.Prober.PacketsShared`, `playability.Listing`). A line one of them refuses does not
  end the other's reading. The video's packets are kept, the text never is, and of every other
  stream only a count and a digest are ([copied tracks](#copied-tracks));
- the readers of the video are handed the video's lines alone, byte for byte as a listing of the
  video alone prints them. ffprobe names a file's streams after its packets, so which stream the
  video is comes from the stream list the gate before has read, and the listing is held to it at its
  end: one whose first video stream is another is of another file, and an error to every reader;
- each side classifies a listing that failed in its own terms. ffprobe exiting non-zero is
  transient to the timing and the copied-track checks; to playability it is deterministic where
  ffprobe printed an error and transient where it printed none. A listing whose run did not end at
  its own exit 0, or that could not be read to its end, is an error to all, however complete what it
  listed looks. So is one beside which the Matroska demuxer said that a read of the file failed:
  ffprobe ends its listing there and still exits 0. The other demuxers end theirs without a word, or
  with the one they have for a file that was cut short, and the source then reads as shorter than
  its output, which is refused as deterministic. Any other message is no verdict, since healthy
  files have a parser complain;
- it answers for one file, in one run of the gates. Nothing in holdfast writes the output once the
  first gate has run, and the listing does not take that on trust: it is handed back only while the
  file's inode, size and modification time are those it had when the listing began, and only while
  the run is not cancelled. Anything else lists the file again;
- it is taken when the first gate asks, of the video alone in a job that copied no audio and no
  subtitle track, and read for playability only on a plan whose gates ask: a remux, or a root with
  `playability_cold_starts: 0` and no closed GOPs declared, does not pay for that reading.

## Copied tracks

<a id="copied-tracks"></a>

**An output replaces its source only when every audio and subtitle track the job copied is the
source's own.** Most jobs encode the picture and copy everything else, and no other gate looks at
what a copied track holds: the intended-stream check counts the streams and reads their tags, the
length gate measures the container and the video, the decode and perceptual gates look at the
picture, and the audio gates hold a track the job encoded to its plan. An output whose main audio
stops half way, or whose subtitle track is there and empty, passes all of them.

The check (`internal/trackcopy`, under the label `stream-parity`) runs right after the timing check,
on every job including a remux, and reads the listings that check has just taken. It pairs the audio
and subtitle tracks the plan copies, in the source's order, with the output's streams of the same
type, in order: a track the plan re-encodes keeps its place and is left out, and one it adds comes
after the copies. The output is refused unless each pair passes all of this:

- **the track reads back in the source's codec.** ffmpeg writes Windows Media Audio or Blu-ray PCM
  into a MOV without an error; every packet is there, and the file names no codec for them, so
  nothing can play it. MPEG audio is one codec under its layers' three names, since an MP4 has one
  name for all of them, and so are Matroska's two names for plain text;
- **its packets are the source's**: as many, of the same bytes, in the same order. That is what a
  stream copy is in any container. ffprobe prints each packet's size and a murmur3 hash of its
  content, and what is kept of a track is how many packets it has, how many bytes, and a SHA-256
  over both fields of every packet, so a film's hundreds of thousands of packets cost no memory;
- **or, where a muxer writes other packets for a faithful copy, they hold the same.** Only then is
  anything more run: one ffmpeg over each file, whatever the number of tracks.

What the muxers of the pinned build rewrite, measured over every container a job writes:

| track | copied into | what changes | compared by |
|---|---|---|---|
| AAC from MPEG-TS or M2TS | Matroska, MP4, MOV, FLV | the ADTS header comes off every packet | its samples |
| AAC from any other container | MPEG-TS, M2TS | an ADTS header goes onto every packet | its samples |
| AC-3 or E-AC-3 from a recording that begins inside a frame | MP4, MOV | the half frame is left out | its samples |
| PCM from FLV | MP4, MOV | the same bytes are cut into other packets | its samples |
| PGS whose segments are packets of their own (M2TS) | Matroska | the segments of one picture are joined | its payload |
| `mov_text` | MP4, MOV | empty samples for the gaps between cues are added and merged | the cues: an empty sample is no packet |

Audio is decoded to compare it, and never compared by its payload as one run of bytes: ADPCM copied
from FLV into MOV keeps every byte and decodes to another sound. The decode takes everything the
packets give, whatever part a container says to skip, since each container writes that down in its
own way; it runs on one thread, and the samples are hashed as 64-bit floats, which hold every
format a decoder gives exactly. It is lenient, as a player's is: a damaged source has the same errors in both
files, and a recording that begins inside a frame has one in the source alone. Two tracks nothing
could be read of are not the same. A Dolby Atmos or DTS:X track is not compared by its samples:
the decoder leaves the object data out, so equal samples say nothing about it.

A pair that differs is deterministic: the same source, configuration and ffmpeg build copy it the
same way. A listing or a hash that could not be run is transient. The refusal names the track as a
player's menu counts it in the source, and what each file holds of it: `audio track 2 (eng, 5.1): the
source has 938 packets up to 20.0 s, the replacement 375 up to 8.0 s`.

What it refuses that no earlier gate did, and that ffmpeg's own copy produces, each with the source
kept:

- a Matroska source none of whose audio blocks is marked as a keyframe: a stream copy drops every
  packet before the first keyframe, so the output's track is empty;
- a codec the output's container has no name for: Windows Media Audio, Vorbis from AVI or WMV, or
  Blu-ray PCM, into MOV;
- a track whose last packet has no duration in the source, into MP4, M4V or MOV: ALAC from Matroska,
  FLAC from AVI or FLV, E-AC-3 and Opus from FLV, or DVD subtitles whose last cue has none. The
  output's edit list ends the track before that packet, so no player plays it (85 ms of an ALAC track
  at 48 kHz);
- a recording whose AAC changes its channels on the way, out of MPEG-TS: the output's one header
  describes one of the two, and the rest no longer decodes;
- CEA-608 captions of the second field of a MOV, which are written back empty, and a `mov_text`
  track whose edit list cuts into it, which comes out one cue short;
- a PGS track with stray bytes behind a picture's last segment, which the muxer leaves out.

What it does not prove: when a copied track is presented, since packets are compared and not their
times; and what a font or a cover picture holds, of which the intended-stream check counts how many
there are.

The cost is no run of its own on an ordinary job. The two listings name every stream now, and hash
each packet they name. In Matroska that reads not one byte more than the video's listing did, since
the demuxer reads every block either way; in MP4 it also reads the audio it used to seek over.

## Playability

<a id="playability"></a>

**An output replaces its source only when it decodes the way players and media servers start it:
from a cold start at a sample of its keyframes, at the keyframes followed by leading pictures,
and segment by segment. That proves one decoder starts it cleanly everywhere it was started; it
does not prove every client plays it.**

### Why playability is not faithfulness

Every gate before this one asks whether the output is faithful to its source: the codec, the
length, the streams, the chapters, the declared metadata, every frame decoding from the first,
and the pictures looking like the source's. None asks whether the output starts where a player
starts it. The decode-integrity gate is one linear decode from frame 0. A player that seeks or
resumes, a media server cutting HLS or DASH segments for a browser, a transcoder seeking with
`-ss`, a hardware decoder handed one segment: each starts decoding at a keyframe in the middle of
the stream with nothing decoded before it, a path a linear decode never takes. An output can be
faithful frame for frame and not start cleanly there.

[Issue #200](https://github.com/NSchatz/holdfast/issues/200) is the case that made it a gate: a
libx265 output coded with open GOPs (CRA keyframes, some followed by RASL pictures that reference
the group before them) passed every gate and stalled several Plex clients about 34 minutes in,
while the source it replaced played through. The defect in that file has not been isolated: the
pinned ffmpeg decodes it, and the other open-GOP outputs audited beside it, cleanly in software
and through NVDEC, linearly and from cold starts at its RASL-bearing CRAs. So this gate is not a
fix for that one stall. It closes the class of path the gates never exercised, and it is
deliberately honest about what it can and cannot see (below).

### What the gate does

The gate (`internal/playability`, gate label `playability`) runs on every encode after the
decode-integrity check and the gates that follow it, and before the perceptual gate. On the
output's first video stream (an attached picture is never it):

1. It lists the stream packet by packet (ffprobe): each packet's presentation time and the
   container's keyframe flag. A cold start is aimed by packet order, never by time, so a
   container that records no presentation time at all (AVI, ASF) is checked as any other.
2. It remuxes the stream, copied and never re-encoded, into fragmented MP4, the shape HLS and
   DASH stream it in, with a fragment starting at every keyframe the container flags (and the
   pictures ahead of the first keyframe kept, `-copyinkf`). The remux
   reads the file from its first byte to its last and seeks nothing, so a container with no
   keyframe index (MPEG-TS) is checked exactly as Matroska and MP4 are. Nothing is written to
   disk: the remux streams into holdfast, and each fragment streams on into the decoders it is
   routed to.
3. **Cold starts** (`playability_cold_starts`, default 16): that many keyframes spread evenly
   across the stream, and up to four times as many of the keyframes followed by leading pictures
   (a picture after the keyframe in decode order but before it in presentation order: in HEVC a
   RASL or RADL picture, in an open-GOP H.264 stream a B picture after a recovery point), spread
   evenly across every such keyframe. Each is a fresh decoder handed the remux's initialisation
   segment and the fragments from that keyframe on, three seconds of decode time, with nothing
   before it: the decoder's start a player makes after a seek.
4. **Segments** (`playability_segments`, default on): the fragments cut into segments of at least
   six seconds, each starting at a keyframe (the first keyframe decoded at least six seconds past the
   last segment's start, as an HLS or DASH segmenter cuts a stream it copies), and each decoded on
   its own by a fresh decoder. Every picture of the output is decoded this way once more, and
   every segment boundary is a cold start of its own.

Every decode is ffmpeg with `-xerror` and `-err_detect +explode`, and it passes only where the
decoder exits 0, prints no error at all at `-v error`, and produces at least one picture. An error
printed beside a clean exit fails it: a decoder starting at a picture whose references it never
decoded prints `Could not find ref with POC` and conceals, and that is exactly the failure the
gate is for. ffprobe lists packets and is never the decoder a verdict is read from: it swallows
decode errors and exits 0.

**The gate judges whether the pictures decode, not whether their timestamps are right.** Each
decoder numbers its pictures in the order it decodes them (`-vf setpts=N`) and keeps those numbers
in the stream's own time base (`-enc_time_base:v demux`), so no container timestamp ever reaches a
verdict. Without that, a stream that decodes cleanly is refused for a timestamp ffmpeg invented:
re-timed onto the frame rate it guesses from the pipe, a variable frame rate stream (24, then 60,
then 30 fps) puts two pictures on one tick, and an AVI or ASF stream with B pictures and no
presentation times repeats one, and the null muxer prints "non monotonically increasing dts".
Whether an output's timestamps match its source's is a timing question for a gate of its own. HDR10
and Dolby Vision profile 8.1 outputs print nothing at any cold start, so every error line the
decoder prints still fails it.

A failure keeps the source. A decode that ran and failed, a stream that cannot be listed, and a
stream that cannot be remuxed into fragmented MP4 are **deterministic**: the same output fails the
same way again, so the file parks at once. Everything that is not evidence about the file is
**transient**: a check that could not be run at all (a binary that did not start, a process killed
by a signal, a cancelled run, an answer this build could not read); a process that exited non-zero
printing no error (ffmpeg stopped by SIGTERM exits 255 and says nothing at `-v error`), since only
an error a decoder printed is a verdict; and a remux that did not carry the stream the listing
describes - a picture for every listed packet, in one fragment per keyframe - which leaves part of
the stream undecoded by the checks and proves nothing about it. The reason names the check, where it
failed ("the keyframe at 2069.069 s", "segment 12 (decode time 66.000 s)") and the decoder's first
error line.

A remux is not held to the gate: its video is the source's own, bit for bit (the video-identity
check), so it starts exactly as the source does, and refusing it would keep a source with the same
property.

The fixture that reds it is an output every gate before it passes, and the decode-integrity gate's
linear decode in particular: an MP4 whose sync-sample table flags a trailing picture as a keyframe
in place of the IDR before it. Every picture decodes from the first frame; a cold start at that
keyframe, and the segment that starts there, decode a picture whose references they never had
(`TestColdStart_AKeyframeFlaggedOnATrailingPictureFails`,
`TestSegments_AFragmentStartingAtATrailingPictureFails`,
`TestPlayability_AnOutputThatDoesNotStartAtAKeyframeIsRefused`). The same output passes every gate
and replaces its source with both keys off (`TestPlayability_TheKeysTurnItOff`). A second fixture
keeps the keyframes and changes the pictures: an open-GOP stream whose RASL pictures are relabelled
RADL in place decodes linearly frame for frame, and a decoder starting at a keyframe decodes
pictures that reference one it never saw (`TestColdStart_RASLPicturesRelabelledRADLFail`, in
Matroska, MP4 and MPEG-TS). Every shape an encoder writes - open and closed GOPs, HEVC, H.264 and
AV1, a variable frame rate, HDR10, Dolby Vision profile 8.1, in Matroska, MP4, MPEG-TS, AVI and ASF
- passes with a cold start at every keyframe, and with the segments alone
(`TestCheck_EveryShapeAnEncoderWritesPasses`).

### What it costs

Per encode: one remux, a read of the whole output (the packet listing is the timing check's,
[read once for both](#one-listing)); one more decode of
the whole video (the segments), in processes of a few seconds each; and up to 16 + 64 short
decodes, each three seconds of video or the one group of pictures it starts, where that is longer.
The remux runs once for both checks. The perceptual gate's two full decodes and the encode itself
remain the costs that dominate a job.

### What it proves and what it does not

- It proves the pinned ffmpeg's software decoder starts the output cleanly at every keyframe it was
  started at and decodes every segment on its own. A keyframe flag on a picture that is not a random
  access point, a segment a decoder cannot start, a stream that cannot be put into the fragmented
  MP4 a media server streams: each is refused before the swap.
- It does not prove that every client plays the file. ffmpeg decoding cleanly is one decoder's
  verdict. Issue #200's output decodes cleanly in ffmpeg on every path tried and still stalled Plex
  clients; a browser's decoder, a TV's hardware decoder and Apple's frameworks each behave in their
  own way, and no gate here runs them. No hardware decoder is used either.
- The cold starts are a sample. With segments on, every segment start is a cold start too, so a
  keyframe is skipped only where it falls inside a segment and outside the sample; such a keyframe
  is decoded only from the keyframe before it.
- It judges whether the pictures decode, not whether their timestamps are right: a decoder's
  timestamps are renumbered before anything reads them, and an output's timing against its
  source's is a separate check's to hold.
- It exercises the decoder's start, not a demuxer's seek: the remux hands each decoder the stream
  from its keyframe, as a correct seek would. A container index that points somewhere other than
  where its keyframe flags say is not looked for. Segments are fragmented MP4 only, not MPEG-TS.

What the gate cannot see is what the encode settings can avoid. For a library a media server
streams, `x265_open_gop: false` codes closed GOPs, every keyframe an IDR that needs nothing before
it, and the fidelity gate then holds the output to that ([closed GOPs](encode-plan.md#closed-gop));
`keep_bit_depth: true` keeps an 8-bit source 8-bit for clients that do not decode HEVC Main 10
([the output bit depth](encode-plan.md#bit-depth)).

### The keys

`playability_cold_starts` (default 16; 0 turns cold starts off) and `playability_segments`
(default `true`) tune the gate or turn either half off, per library root
([docs/profiles.md](../profiles.md#playability)). At their defaults they move no profile digest;
any other value is a different profile and digests apart. No guard reads them, so changing them
re-opens no row: a file parked by this gate comes back through `holdfast requeue --failed` or by
its path ([docs/requeue.md](../requeue.md)).

## Where the encode is written, and why the swap shape never moves

Where the encode is WRITTEN is configurable and the swap is not. By default it is
a temp beside the source and that rename is the only filesystem mutation there is.
With `scratch_dir` set the encoder writes into the scratch directory, nothing at
all appears under the source's directory until the gates have accepted, and the
accepted bytes are then copied into a temp beside the source - proved identical to
what the gates passed - for the same rename. Never a rename or a move out of the
scratch directory onto the source or into its directory: one swap shape on every
mount is what keeps the EXDEV refusal meaning what it says.

The scratch directory's own reference - what it costs, what it does not move and
how it is validated - is [docs/scratch.md](../scratch.md).

## What the invariant does not close

The guard that refuses a swap onto a source rewritten mid-encode compares
attributes at a resolution the storage decides, so it has a residual window, and
that window is wider on a network mount than on a local one. Neither window is
something the swap shape narrows. Both are measured, recorded per job and written
down in [docs/filesystem.md](../filesystem.md#residual-window-local).

What a swap CHANGES about the file it publishes - mode, ownership, modification
time, ACLs and xattrs - is a separate obligation, stated in
[docs/docker.md](../docker.md#swap-metadata).
