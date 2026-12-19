package m4a

import (
	"strings"
	"testing"
)

// TestValidateFLACConfig exercises the FLAC config validator directly. CodeGraph
// reported it and validateFlacStreamInfo as having no covering tests, yet they are
// the gate that keeps a dfLa from disagreeing with its sample entry, so pin every
// branch here rather than only through the writer's round-trip tests.
func TestValidateFLACConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		cfg     WriterConfig
		wantErr string // substring; "" means the config must be accepted
	}{
		{
			name: "eight channels at the FLAC maximum",
			cfg:  WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: maxFLACChannels, STREAMINFO: flacStreamInfo(44100, maxFLACChannels)},
		},
		{
			name:    "nine channels above the FLAC maximum",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: maxFLACChannels + 1},
			wantErr: "out of range for FLAC",
		},
		{
			name: "sample rate at the STREAMINFO maximum",
			cfg:  WriterConfig{Codec: CodecFLAC, SampleRate: maxFLACSampleRate, Channels: 1, STREAMINFO: flacStreamInfo(maxFLACSampleRate, 1)},
		},
		{
			name:    "sample rate above the STREAMINFO maximum",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: maxFLACSampleRate + 1, Channels: 1},
			wantErr: "exceeds the maximum",
		},
		{
			name:    "STREAMINFO of the wrong length",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: make([]byte, 20)},
			wantErr: "want 34 or 0",
		},
		{
			name: "empty STREAMINFO deferred to SetSTREAMINFO",
			cfg:  WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: nil},
		},
		{
			name:    "all-zero STREAMINFO",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: make([]byte, flacStreamInfoLen)},
			wantErr: "0 Hz disagrees",
		},
		{
			name: "populated STREAMINFO agreeing with the config",
			cfg:  WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: flacStreamInfo(44100, 1)},
		},
		{
			name:    "populated STREAMINFO sample rate disagreeing",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: flacStreamInfo(48000, 1)},
			wantErr: "sample rate",
		},
		{
			name:    "populated STREAMINFO channel count disagreeing",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: flacStreamInfo(44100, 2)},
			wantErr: "channel count",
		},
		{
			name:    "STREAMINFO bit depth left unset",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: flacStreamInfoDepth(1)},
			wantErr: "go-m4a: FLAC STREAMINFO bit depth 1 is below",
		},
		{
			name:    "STREAMINFO bit depth one below the FLAC minimum",
			cfg:     WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: flacStreamInfoDepth(3)},
			wantErr: "bit depth 3 is below",
		},
		{
			name: "STREAMINFO bit depth at the FLAC minimum",
			cfg:  WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: flacStreamInfoDepth(4)},
		},
		{
			name: "STREAMINFO bit depth at the FLAC maximum",
			cfg:  WriterConfig{Codec: CodecFLAC, SampleRate: 44100, Channels: 1, STREAMINFO: flacStreamInfoDepth(32)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateFLACConfig(tc.cfg)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("validateFLACConfig accepted a valid config, got %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("validateFLACConfig accepted an invalid config, want error containing %q", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestValidateFlacStreamInfo pins the cross-check helper directly, including the
// no-op case (a non-34-byte length) and the all-zero block, whose rate of 0 never
// agrees with a config. Messages here are not "go-m4a:"-prefixed by design; the
// callers add the package prefix.
func TestValidateFlacStreamInfo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		streamInfo []byte
		channels   int
		sampleRate int
		wantErr    string
	}{
		{
			name:       "wrong length is a no-op",
			streamInfo: make([]byte, 20),
			channels:   1,
			sampleRate: 44100,
		},
		{
			name:       "all-zero block",
			streamInfo: make([]byte, flacStreamInfoLen),
			channels:   1, // the count an all-zero block declares, so only the rate disagrees
			sampleRate: 44100,
			wantErr:    "0 Hz disagrees",
		},
		{
			name:       "populated block agreeing with the config",
			streamInfo: flacStreamInfo(44100, 1),
			channels:   1,
			sampleRate: 44100,
		},
		{
			name:       "sample rate disagreeing",
			streamInfo: flacStreamInfo(48000, 2),
			channels:   2,
			sampleRate: 44100,
			wantErr:    "sample rate",
		},
		{
			name:       "channel count disagreeing",
			streamInfo: flacStreamInfo(44100, 2),
			channels:   1,
			sampleRate: 44100,
			wantErr:    "channel count",
		},
		{
			name:       "populated block agreeing at eight channels",
			streamInfo: flacStreamInfo(96000, 8),
			channels:   8,
			sampleRate: 96000,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateFlacStreamInfo(tc.streamInfo, tc.channels, tc.sampleRate)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("validateFlacStreamInfo rejected an allowed block, got %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("validateFlacStreamInfo accepted a bad block, want error containing %q", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}
