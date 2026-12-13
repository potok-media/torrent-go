package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/asticode/go-astiav"
)

// continuousMovFlags keeps one fragmented-MP4 timeline alive across every segment in an epoch.
// frag_custom makes av_write_frame(nil) the only fragment boundary; delay_moov+frag_discont retain
// the source's absolute decode time when an epoch starts after a seek.
const continuousMovFlags = "+delay_moov+frag_custom+frag_discont+default_base_moof"

// ContinuousSegmenter copy-remuxes one H.264 or AAC stream into consecutive fMP4 media segments.
//
// Unlike Segment, it owns one demuxer and one muxer for its entire lifetime. Next must be called with
// adjacent source-time windows. The first packet beyond a window is retained for the next call, so the
// final sample duration in segment N and the first decode timestamp in segment N+1 come from the same
// packet sequence rather than from two independent seeks.
type ContinuousSegmenter struct {
	ifc      *astiav.FormatContext
	icleanup func()
	ofc      *astiav.FormatContext
	ocleanup func()
	mw       *memWriter
	fw       *fragWriter

	streamIdx int
	outIdx    int
	inTB      astiav.Rational
	outTB     astiav.Rational
	lastDTS   map[int]int64
	pending   *astiav.Packet

	nextStart    float64
	outputOffset int64
	eof          bool
	closed       bool
}

// NewContinuousSegmenter starts a copy epoch at startSec. The source must stay open until Close.
func NewContinuousSegmenter(ctx context.Context, src io.ReadSeeker, streamIdx int, startSec float64) (*ContinuousSegmenter, error) {
	ifc, icleanup, err := openDemux(ctx, src)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*ContinuousSegmenter, error) {
		icleanup()
		return nil, err
	}

	inStreams := ifc.Streams()
	if streamIdx < 0 || streamIdx >= len(inStreams) {
		return fail(fmt.Errorf("media: input stream %d out of range (have %d)", streamIdx, len(inStreams)))
	}
	in := inStreams[streamIdx]
	codecID := in.CodecParameters().CodecID()
	mediaType := in.CodecParameters().MediaType()
	if !((mediaType == astiav.MediaTypeVideo && codecID == astiav.CodecIDH264) ||
		(mediaType == astiav.MediaTypeAudio && codecID == astiav.CodecIDAac)) {
		return fail(fmt.Errorf("media: continuous copy does not support %s/%s", mediaType.String(), codecID.String()))
	}

	mw := &memWriter{}
	ofc, ocleanup, err := openOutput(mw)
	if err != nil {
		return fail(err)
	}
	failOutput := func(err error) (*ContinuousSegmenter, error) {
		ocleanup()
		icleanup()
		return nil, err
	}

	out := ofc.NewStream(nil)
	if out == nil {
		return failOutput(errors.New("media: new continuous output stream"))
	}
	if err := in.CodecParameters().Copy(out.CodecParameters()); err != nil {
		return failOutput(fmt.Errorf("media: copy continuous codec params: %w", err))
	}
	out.CodecParameters().SetCodecTag(0)
	out.SetTimeBase(in.TimeBase())

	dict := astiav.NewDictionary()
	defer dict.Free()
	if err := setFragOpts(dict, continuousMovFlags); err != nil {
		return failOutput(err)
	}
	if err := ofc.WriteHeader(dict); err != nil {
		return failOutput(fmt.Errorf("media: write continuous header: %w", err))
	}

	// MKV Cues usually index video only. Audio epochs therefore seek on the real video track when
	// available, then clip audio packets to startSec, avoiding a linear parse from the file's front.
	seekIdx, seekTB := streamIdx, in.TimeBase()
	if mediaType != astiav.MediaTypeVideo {
		for _, candidate := range inStreams {
			if candidate.CodecParameters().MediaType() == astiav.MediaTypeVideo &&
				!candidate.DispositionFlags().Has(astiav.DispositionFlagAttachedPic) {
				seekIdx, seekTB = candidate.Index(), candidate.TimeBase()
				break
			}
		}
	}
	seekTS := secondsToTicks(startSec, seekTB)
	if err := ifc.SeekFrame(seekIdx, seekTS, astiav.SeekFlags(astiav.SeekFlagBackward)); err != nil {
		return failOutput(fmt.Errorf("media: continuous seek: %w", err))
	}

	s := &ContinuousSegmenter{
		ifc:       ifc,
		icleanup:  icleanup,
		ofc:       ofc,
		ocleanup:  ocleanup,
		mw:        mw,
		streamIdx: streamIdx,
		outIdx:    out.Index(),
		inTB:      in.TimeBase(),
		outTB:     out.TimeBase(),
		lastDTS:   make(map[int]int64),
		nextStart: startSec,
	}
	s.fw = newFragWriter(ofc)
	s.fw.direct = true
	return s, nil
}

// Next emits the next adjacent media segment covering [startSec,endSec).
func (s *ContinuousSegmenter) Next(startSec, endSec float64) ([]byte, error) {
	if s.closed {
		return nil, errors.New("media: continuous segmenter is closed")
	}
	if s.eof {
		return nil, io.EOF
	}
	if endSec <= startSec {
		return nil, fmt.Errorf("media: invalid continuous window [%.6f,%.6f)", startSec, endSec)
	}
	// A one-tick-sized tolerance accepts harmless float reconstruction of the same playlist boundary.
	tolerance := math.Abs(float64(s.inTB.Num()) / float64(s.inTB.Den()))
	if math.Abs(startSec-s.nextStart) > tolerance {
		return nil, fmt.Errorf("media: non-adjacent continuous window: got %.6f, want %.6f", startSec, s.nextStart)
	}

	startTS := secondsToTicks(startSec, s.inTB)
	endTS := secondsToTicks(endSec, s.inTB)
	wrote := false
	pkt := astiav.AllocPacket()
	defer pkt.Free()

	for {
		var current *astiav.Packet
		if s.pending != nil {
			current = s.pending
			s.pending = nil
		} else {
			if err := s.ifc.ReadFrame(pkt); err != nil {
				if errors.Is(err, astiav.ErrEof) {
					s.eof = true
					break
				}
				pkt.Unref()
				return nil, fmt.Errorf("media: continuous read frame: %w", err)
			}
			if pkt.StreamIndex() != s.streamIdx {
				pkt.Unref()
				continue
			}
			current = pkt
		}

		pts := current.Pts()
		if pts == noPTS {
			pts = current.Dts()
			if pts != noPTS {
				current.SetPts(pts)
			}
		}
		if pts != noPTS && pts < startTS {
			current.Unref()
			if current != pkt {
				current.Free()
			}
			continue
		}
		if pts != noPTS && pts >= endTS && wrote {
			nextDTS := current.Dts()
			if nextDTS == noPTS {
				nextDTS = pts
			}
			if nextDTS != noPTS {
				s.fw.setNextDTS(s.outIdx, astiav.RescaleQ(nextDTS, s.inTB, s.outTB))
			}
			s.pending = current.Clone()
			current.Unref()
			if current != pkt {
				current.Free()
			}
			if s.pending == nil {
				return nil, errors.New("media: continuous pending packet clone failed")
			}
			break
		}

		current.SetStreamIndex(s.outIdx)
		current.RescaleTs(s.inTB, s.outTB)
		sanitizeCopyDTS(current, s.outIdx, s.lastDTS)
		if err := s.fw.write(current); err != nil {
			current.Unref()
			if current != pkt {
				current.Free()
			}
			return nil, err
		}
		wrote = true
		current.Unref()
		if current != pkt {
			current.Free()
		}
	}

	if !wrote {
		if s.eof {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("media: continuous window [%.6f,%.6f) contains no packets", startSec, endSec)
	}
	if err := s.fw.finish(); err != nil {
		return nil, err
	}
	data, err := flushContinuousFragment(s.ofc, s.mw, &s.outputOffset)
	if err != nil {
		return nil, err
	}
	s.nextStart = endSec
	return data, nil
}

func flushContinuousFragment(ofc *astiav.FormatContext, mw *memWriter, outputOffset *int64) ([]byte, error) {
	// With frag_custom, a nil packet commits exactly one fragment while keeping the muxer alive.
	if err := ofc.WriteFrame(nil); err != nil {
		return nil, fmt.Errorf("media: flush continuous fragment: %w", err)
	}

	full := mw.Bytes()
	endOffset := mw.End()
	startOffset := *outputOffset
	if startOffset == 0 {
		startOffset = mw.base + firstBoxOffset(full, "moof")
		// delay_moov uses the first explicit cut to freeze and write the movie header. The media
		// fragment becomes publishable on the following custom flush.
		if startOffset < mw.base {
			if err := ofc.WriteFrame(nil); err != nil {
				return nil, fmt.Errorf("media: flush first continuous fragment: %w", err)
			}
			full = mw.Bytes()
			endOffset = mw.End()
			startOffset = mw.base + firstBoxOffset(full, "moof")
		}
	}
	if startOffset < mw.base || startOffset >= endOffset {
		return nil, fmt.Errorf("media: continuous fragment has no moof (bytes=%d)", endOffset)
	}
	localStart := startOffset - mw.base
	localEnd := endOffset - mw.base
	data := append([]byte(nil), full[localStart:localEnd]...)
	*outputOffset = endOffset
	if err := mw.DiscardBefore(endOffset); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *ContinuousSegmenter) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	if s.pending != nil {
		s.pending.Free()
		s.pending = nil
	}
	s.fw.free()
	s.ocleanup()
	s.icleanup()
}
