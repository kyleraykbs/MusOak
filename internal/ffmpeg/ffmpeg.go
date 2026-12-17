// Package ffmpeg wraps the ffmpeg and ffprobe binaries: probing and the
// opus transcode every stored rendition goes through.
package ffmpeg

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Executable names; overridable for tests or bundled copies.
var (
	ffmpegName  = "ffmpeg"
	ffprobeName = "ffprobe"
)

// SetBinaries overrides the ffmpeg and ffprobe executables.
func SetBinaries(ffmpeg, ffprobe string) {
	ffmpegName = ffmpeg
	ffprobeName = ffprobe
}

// Missing lists required binaries that are not on PATH.
func Missing() []string {
	var missing []string
	for _, name := range []string{ffmpegName, ffprobeName} {
		if _, err := exec.LookPath(name); err != nil {
			missing = append(missing, name)
		}
	}
	return missing
}

// Duration probes the container duration of path.
func Duration(ctx context.Context, path string) (time.Duration, error) {
	out, err := run(ctx, ffprobeName,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path)
	if err != nil {
		return 0, err
	}
	secs, err := strconv.ParseFloat(strings.TrimSpace(out), 64)
	if err != nil {
		return 0, fmt.Errorf("ffprobe: duration %q of %s: %w", strings.TrimSpace(out), path, err)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// AudioCodec returns the codec name of the first audio stream.
func AudioCodec(ctx context.Context, path string) (string, error) {
	out, err := run(ctx, ffprobeName,
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path)
	if err != nil {
		return "", err
	}
	codec := strings.TrimSpace(out)
	if codec == "" {
		return "", fmt.Errorf("ffprobe: no audio stream in %s", path)
	}
	return codec, nil
}

// ToOpus writes dst as an Ogg/Opus file. Opus input is remuxed bit-exactly,
// anything else is encoded. Silence at either end is cut, so the stored file
// starts where the sound starts and stops where it stops.
func ToOpus(ctx context.Context, src, dst string) error {
	start, end := Silence(ctx, src)
	return trimTo(ctx, src, dst, start, end, 0, nil)
}

// ScaleImage writes dst as a JPEG no wider than width, keeping the aspect ratio.
//
// A cover is stored at whatever the provider or the uploader had - this library
// holds 4-megapixel phone photos next to 544px provider art - and a song row
// draws it in 32px. The derivative is for the row; the original stays for the
// pages that draw it large.
//
// Only downscaling happens: `min(iw,W)` keeps a source that is already narrower
// as it is, because an upscaled thumbnail is a bigger file of no more picture.
// The first frame is what is taken, which is the whole of a JPEG or PNG and the
// opening image of a GIF.
func ScaleImage(ctx context.Context, src, dst string, width int) error {
	if width < 1 {
		return fmt.Errorf("ffmpeg: refusing a thumbnail width of %d", width)
	}
	_, err := run(ctx, ffmpegName,
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", src,
		"-frames:v", "1",
		"-vf", fmt.Sprintf("scale='min(iw,%d)':-2", width),
		"-q:v", "4",
		"-f", "mjpeg", dst)
	return err
}

// ProgressFunc receives a transcode's own position while it runs: done out of
// total, both millisecond counts. Total <= 0 means the source's length is not
// known, which is reported rather than guessed. Nil is allowed.
//
// It is not a provider.ProgressFunc on purpose: this package is below the
// provider boundary, and the provider package imports ffmpeg for its test
// build, so reaching back up would be an import cycle under that build tag. The
// caller names the stage: a conversion here is provider.StageConvert.
type ProgressFunc func(done, total time.Duration)

// ToOpusWithProgress is ToOpus with the transcode's own progress: ffmpeg is
// asked for its `-progress` stream and every reading in it is handed to
// progress, so a client's bar moves while a file is being written instead of
// sitting still until it is finished.
//
// The total is the source's length, probed once here rather than again for the
// trim. ffmpeg reaches the end of the output before the end of what it was
// given whenever trailing silence is cut, so its closing reading - the one that
// says it is done - reports the whole length: the stage is over, and a bar left
// at 98% would be lying about that.
func ToOpusWithProgress(ctx context.Context, src, dst string, progress ProgressFunc) error {
	length, err := Duration(ctx, src)
	if err != nil {
		// An unreadable length is not a reason to refuse the file: the
		// conversion reports what it can, and TrimTo reports the failure if the
		// source really cannot be read.
		length = 0
	}
	start, end := silence(ctx, src, length)
	return trimTo(ctx, src, dst, start, end, length, progress)
}

// Silence reports where a file's sound starts and stops: start is zero when it
// does not open on silence worth cutting, end is zero when it does not close
// on any.
//
// A download often opens or ends on a second or two of silence. At the end it
// is the room sitting quiet before the next song - the room plays to the end of
// the file - and at either end it is a gap a crossfade fades into nothing.
func Silence(ctx context.Context, src string) (start, end time.Duration) {
	duration, err := Duration(ctx, src)
	if err != nil {
		return 0, 0
	}
	return silence(ctx, src, duration)
}

// silence is Silence with the length already probed.
func silence(ctx context.Context, src string, duration time.Duration) (start, end time.Duration) {
	start, end, err := AudibleSpan(ctx, src, duration)
	if err != nil {
		return 0, 0
	}
	if start < silenceFloor {
		start = 0
	}
	if end <= 0 || duration-end < silenceFloor {
		end = 0
	}
	// Nothing audible at all, or a cut that would leave nearly nothing: the
	// file is kept as it is rather than trimmed to a blip.
	if end > 0 && end-start < time.Second {
		return 0, 0
	}
	return start, end
}

// TrimTo writes src as an Ogg/Opus file holding only start to end; a zero
// start keeps the opening and a zero end the close. Opus input is copied
// bit-exactly; anything else is encoded, and either way every sample that is
// kept is the sample that was there.
func TrimTo(ctx context.Context, src, dst string, start, end time.Duration) error {
	return trimTo(ctx, src, dst, start, end, 0, nil)
}

// trimTo is the one transcode: total is the source's length, for the progress
// reading to count against, and progress is nil when nobody is listening.
func trimTo(ctx context.Context, src, dst string, start, end, total time.Duration, progress ProgressFunc) error {
	codec, err := AudioCodec(ctx, src)
	if err != nil {
		return err
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", src, "-vn"}
	if strings.EqualFold(codec, "opus") {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "libopus", "-b:a", "192k")
	}
	if start > 0 {
		args = append(args, "-ss", strconv.FormatFloat(start.Seconds(), 'f', 3, 64))
	}
	if end > 0 {
		args = append(args, "-t", strconv.FormatFloat((end-start).Seconds(), 'f', 3, 64))
	}
	if progress != nil {
		args = append(args, "-progress", "pipe:1")
	}
	args = append(args, "-f", "opus", dst)
	if progress == nil {
		if _, err := run(ctx, ffmpegName, args...); err != nil {
			return err
		}
		return nil
	}
	return runWithProgress(ctx, ffmpegName, args, total, progress)
}

// silenceFloor is how much silence at either end of a file is worth cutting.
// Anything shorter is the tail of a fade or a breath before the downbeat, not
// a gap.
const silenceFloor = 300 * time.Millisecond

// execTimeout bounds one ffmpeg or ffprobe run. Every call goes through run,
// runCombined or runWithProgress, and any of them can hang: a probe on a file
// nobody closes, a transcode on a pipe that stops feeding. The caller's own
// deadline cannot be the bound, because the media fetches probe and trim on a
// context detached from the request - a client hanging up must not abandon work
// everybody shares - and a detached context has no deadline at all. This is the
// ceiling on every run, and it is longer than any song takes to probe or encode.
const execTimeout = 15 * time.Minute

var (
	silenceStartPattern = regexp.MustCompile(`silence_start: ([0-9.]+)`)
	silenceEndPattern   = regexp.MustCompile(`silence_end: ([0-9.]+)`)
)

// AudibleSpan reports where a file's sound starts and stops: start is zero when
// it does not open on silence, end is zero when it does not close on it.
// Downloads routinely carry a second or two at either end.
func AudibleSpan(ctx context.Context, path string, duration time.Duration) (start, end time.Duration, err error) {
	out, err := runCombined(ctx, ffmpegName,
		"-hide_banner", "-nostats",
		"-i", path,
		"-af", "silencedetect=noise=-50dB:d=0.3",
		"-f", "null", "-")
	if err != nil {
		return 0, 0, err
	}
	starts := silenceStartPattern.FindAllStringSubmatch(out, -1)
	ends := silenceEndPattern.FindAllStringSubmatch(out, -1)
	if len(starts) == 0 || len(ends) == 0 {
		return 0, 0, nil
	}
	seconds := func(match []string) (float64, bool) {
		value, err := strconv.ParseFloat(match[1], 64)
		return value, err == nil
	}
	// Only a silence that opens the file is leading silence, and only one that
	// runs to its end is trailing silence; one in the middle is part of the
	// music.
	if firstStart, ok := seconds(starts[0]); ok && firstStart <= 0.05 {
		if firstEnd, ok := seconds(ends[0]); ok && duration.Seconds()-firstEnd > 0.15 {
			start = time.Duration(firstEnd * float64(time.Second))
		}
	}
	lastStart, okStart := seconds(starts[len(starts)-1])
	lastEnd, okEnd := seconds(ends[len(ends)-1])
	if okStart && okEnd && duration.Seconds()-lastEnd <= 0.15 {
		end = time.Duration(lastStart * float64(time.Second))
	}
	return start, end, nil
}

// runWithProgress runs one ffmpeg pass and reads the key/value stream that
// -progress writes to stdout, reporting the transcode's position as it arrives.
//
// ffmpeg writes a block of keys once per stats period - half a second by
// default - so a conversion reports about twice a second. A reading that repeats
// the last one is dropped, which also collapses the two names ffmpeg gives the
// same position in each block.
func runWithProgress(ctx context.Context, bin string, args []string, total time.Duration, progress ProgressFunc) error {
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("%s: %w", bin, err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: %w", bin, err)
	}

	var last int64 = -1
	report := func(done time.Duration) {
		ms := done.Milliseconds()
		if ms == last {
			return
		}
		last = ms
		progress(done, total)
	}

	var done time.Duration
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		value, end, ok := parseProgressLine(scanner.Text())
		if !ok {
			continue
		}
		if value > 0 {
			done = value
		}
		if end {
			// ffmpeg is finished with the output. A trim can stop it short of
			// the source's end, and a bar left at 98% would be lying about a
			// stage that is over, so the closing reading is the whole length
			// when one is known.
			if total > 0 {
				done = total
			}
		}
		report(done)
	}
	scanErr := scanner.Err()
	if waitErr := cmd.Wait(); waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return fmt.Errorf("%s: %w", bin, waitErr)
		}
		return fmt.Errorf("%s: %w: %s", bin, waitErr, msg)
	}
	if scanErr != nil {
		return fmt.Errorf("%s: read progress: %w", bin, scanErr)
	}
	return nil
}

// parseProgressLine reads one line of ffmpeg's -progress stream, which is a
// stream of key=value lines. value is the transcode's position when the line
// carries one; end is true for the progress=end line that closes a run; ok is
// false for keys this package has no use for.
//
// out_time_us and out_time_ms both hold microseconds: ffmpeg has printed the
// same number under both names for so long that the "ms" one is a misnomer
// everyone reads as microseconds. total_size is written too, but it counts bytes
// of output while the position here is counted in milliseconds, so mixing the
// two would be a fraction of nothing.
func parseProgressLine(line string) (value time.Duration, end bool, ok bool) {
	key, raw, found := strings.Cut(strings.TrimSpace(line), "=")
	if !found {
		return 0, false, false
	}
	switch strings.TrimSpace(key) {
	case "out_time_us", "out_time_ms":
		micros, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || micros < 0 {
			return 0, false, false
		}
		return time.Duration(micros) * time.Microsecond, false, true
	case "progress":
		return 0, strings.TrimSpace(raw) == "end", true
	}
	return 0, false, false
}

// Loudness is a file's integrated loudness in LUFS (EBU R128), read from
// ffmpeg's ebur128 summary. It decodes the whole file once - about a second for
// a song - and is what a player levels songs from different sources with.
func Loudness(ctx context.Context, path string) (float64, error) {
	out, err := runCombined(ctx, ffmpegName, "-hide_banner", "-nostats", "-i", path,
		"-af", "ebur128=framelog=quiet", "-f", "null", "-")
	if err != nil {
		return 0, err
	}
	return parseIntegratedLoudness(out)
}

// parseIntegratedLoudness finds the "I: -12.3 LUFS" line of the summary that
// follows "Integrated loudness:". Silence reads as -70, the meter's floor.
func parseIntegratedLoudness(out string) (float64, error) {
	at := strings.LastIndex(out, "Integrated loudness:")
	if at < 0 {
		return 0, errors.New("ffmpeg: no loudness summary in its output")
	}
	for _, line := range strings.Split(out[at:], "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "I:" && fields[2] == "LUFS" {
			value, err := strconv.ParseFloat(fields[1], 64)
			if err != nil {
				return 0, fmt.Errorf("ffmpeg: read loudness %q: %w", fields[1], err)
			}
			return value, nil
		}
	}
	return 0, errors.New("ffmpeg: no integrated loudness in its summary")
}

// runCombined runs a command and returns everything it said, whichever stream
// said it: silencedetect reports on stderr.
func runCombined(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s: %w", bin, err)
	}
	return out.String(), nil
}

func run(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return "", fmt.Errorf("%s: %w", bin, err)
		}
		return "", fmt.Errorf("%s: %w: %s", bin, err, msg)
	}
	return stdout.String(), nil
}
