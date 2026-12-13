package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/asticode/go-astiav"
)

// ContinuousVideoSegmenter owns one decode/encode/mux pipeline for a transcoded video epoch.
// Segment boundaries are forced intra frames in the same encoder timeline, never fresh encoders.
type ContinuousVideoSegmenter struct {
	ifc      *astiav.FormatContext
	icleanup func()
	ofc      *astiav.FormatContext
	ocleanup func()
	mw       *memWriter
	fw       *fragWriter
	encoder  *videoEncoder
	release  func()

	streamIdx int
	inTB      astiav.Rational

	nextStart    float64
	outputOffset int64
	eof          bool
	closed       bool
}

func NewContinuousVideoSegmenter(ctx context.Context, src io.ReadSeeker, streamIdx int, startSec float64) (*ContinuousVideoSegmenter, error) {
	release, err := processVideoTranscodes.acquire(ctx)
	if err != nil {
		return nil, err
	}
	failAdmission := func(err error) (*ContinuousVideoSegmenter, error) {
		release()
		return nil, err
	}

	ifc, icleanup, err := openDemux(ctx, src)
	if err != nil {
		return failAdmission(err)
	}
	failInput := func(err error) (*ContinuousVideoSegmenter, error) {
		icleanup()
		release()
		return nil, err
	}
	if streamIdx < 0 || streamIdx >= len(ifc.Streams()) {
		return failInput(fmt.Errorf("media: input stream %d out of range", streamIdx))
	}
	in := ifc.Streams()[streamIdx]
	if in.CodecParameters().MediaType() != astiav.MediaTypeVideo {
		return failInput(fmt.Errorf("media: stream %d is not video", streamIdx))
	}

	mw := &memWriter{}
	ofc, ocleanup, err := openOutput(mw)
	if err != nil {
		return failInput(err)
	}
	failOutput := func(err error) (*ContinuousVideoSegmenter, error) {
		ocleanup()
		icleanup()
		release()
		return nil, err
	}

	fw := newFragWriter(ofc)
	fw.direct = true
	startTS := secondsToTicks(startSec, in.TimeBase())
	encoder, err := newVideoEncoder(ifc, ofc, streamIdx, startTS, math.MaxInt64, fw)
	if err != nil {
		fw.free()
		return failOutput(err)
	}
	failEncoder := func(err error) (*ContinuousVideoSegmenter, error) {
		encoder.free()
		fw.free()
		return failOutput(err)
	}

	dict := astiav.NewDictionary()
	defer dict.Free()
	if err := setFragOpts(dict, continuousMovFlags); err != nil {
		return failEncoder(err)
	}
	if err := ofc.WriteHeader(dict); err != nil {
		return failEncoder(fmt.Errorf("media: write continuous video header: %w", err))
	}
	if err := ifc.SeekFrame(streamIdx, startTS, astiav.SeekFlags(astiav.SeekFlagBackward)); err != nil {
		return failEncoder(fmt.Errorf("media: continuous video seek: %w", err))
	}

	return &ContinuousVideoSegmenter{
		ifc:       ifc,
		icleanup:  icleanup,
		ofc:       ofc,
		ocleanup:  ocleanup,
		mw:        mw,
		fw:        fw,
		encoder:   encoder,
		release:   release,
		streamIdx: streamIdx,
		inTB:      in.TimeBase(),
		nextStart: startSec,
	}, nil
}

func (s *ContinuousVideoSegmenter) Next(startSec, endSec float64) ([]byte, error) {
	if s.closed {
		return nil, errors.New("media: continuous video segmenter is closed")
	}
	if s.eof {
		return nil, io.EOF
	}
	if endSec <= startSec {
		return nil, fmt.Errorf("media: invalid continuous video window [%.6f,%.6f)", startSec, endSec)
	}
	tolerance := math.Abs(float64(s.inTB.Num()) / float64(s.inTB.Den()))
	if math.Abs(startSec-s.nextStart) > tolerance {
		return nil, fmt.Errorf("media: non-adjacent continuous video window: got %.6f, want %.6f", startSec, s.nextStart)
	}

	endSourceTS := secondsToTicks(endSec, s.inTB)
	endOutputTS := secondsToTicks(endSec, s.ofc.Streams()[s.encoder.outIdx].TimeBase())
	s.encoder.forceKeyframeAt = endSourceTS
	if err := s.fw.startFragment(endOutputTS); err != nil {
		return nil, err
	}

	pkt := astiav.AllocPacket()
	defer pkt.Free()
	for !s.fw.cut {
		if err := s.ifc.ReadFrame(pkt); err != nil {
			if !errors.Is(err, astiav.ErrEof) {
				pkt.Unref()
				return nil, fmt.Errorf("media: continuous video read frame: %w", err)
			}
			s.eof = true
			if err := s.encoder.flush(); err != nil {
				return nil, err
			}
			break
		}
		if pkt.StreamIndex() == s.streamIdx {
			if err := s.encoder.feed(pkt); err != nil {
				pkt.Unref()
				return nil, err
			}
		}
		pkt.Unref()
	}

	if len(s.fw.held) == 0 {
		if s.eof {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("media: continuous video window [%.6f,%.6f) contains no packets", startSec, endSec)
	}
	if nextDTS, ok := s.fw.boundaryDTS(s.encoder.outIdx); ok {
		s.fw.setNextDTS(s.encoder.outIdx, nextDTS)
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

func (s *ContinuousVideoSegmenter) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	s.encoder.free()
	s.fw.free()
	s.ocleanup()
	s.icleanup()
	s.release()
}
