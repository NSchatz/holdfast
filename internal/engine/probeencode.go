package engine

import (
	"context"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/encoder/hwprobe"
	"github.com/NSchatz/holdfast/internal/hwdevice"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/procwatch"
)

// probeStall is the stall watch of a probe's encode (docs/encode-stall.md#probe). A job waits half an
// hour for a library mount that does not answer. A probe reads two small frames from the temporary
// directory, so it has nothing to wait for. A variable only so that a test can shorten it.
var probeStall = procwatch.Options{Limit: time.Minute}

// ProbeEncode is the encode a capability probe runs (hwprobe.EncodeFunc): this build's own
// encoder, deriving the probe's plan from cfg's top level with the encoder set to the one
// probed and the pixel format to the probe's, through the derivation and the command-line
// builder every job's encode goes through - the device options, the upload, the explicit
// pixel format, the quality option and the container included. A probe therefore cannot pass
// on a command line no job would run, nor fail on one no job would run
// (docs/design/hardware.md#probe). x265 is the libx265 parallelism those jobs run with, zero where
// they are told none.
//
// The encode profiles are dropped: they select by path, and a probe's clip is under none. So are the
// audio keys: they ask nothing of the video encoder, the clip has no audio, and a plan refuses to
// transform audio it has no stream map for.
func ProbeEncode(cfg config.Config, ffmpeg string, prober *probe.Prober, devices hwdevice.Assignment,
	x265 encoder.X265Parallelism) hwprobe.EncodeFunc {
	return func(ctx context.Context, spec encoder.Spec, pixelFormat, src, out string) error {
		c := cfg
		c.Encoder = spec.Key
		if pixelFormat != "" {
			c.PixelFormat = pixelFormat
		}
		c.EncodeProfiles = nil
		prof := c.TopLevelProfile().WithoutAudio()
		return FFmpegEncoder{FFmpeg: ffmpeg, Cfg: c, Prof: &prof, Probe: prober, X265: x265, Devices: devices,
			stall: probeStall}.Encode(ctx, src, out, nil)
	}
}
