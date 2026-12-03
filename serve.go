package main

// THE REQUEST LOOP, SHARED BY EVERY TRANSPORT.
//
// It is here, not in a per-OS file, because it is the same loop for a virtio-serial device (Linux,
// Windows) and for the reverse TCP channel (-connect, every OS). Only the two io ends differ by
// transport; the framing, the op dispatch and the reply writing do not. Keeping it portable is what
// lets connect.go (built on every platform) use it without a build tag.

import (
	"errors"
	"io"
)

// servePort reads requests and writes replies until the connection ends.
func servePort(in io.Reader, out io.Writer, token string) error {
	s := newServer(token)
	for {
		var req Request
		if err := ReadFrame(in, &req); err != nil {
			if errors.Is(err, errBadFrame) {
				// A frame the host cannot write is not worth answering on the same stream twice:
				// say so once, then stop. The host will restart the connection.
				_ = WriteFrame(out, Reply{ID: req.ID, OK: false,
					Error: &ProtoErr{Code: ErrBadFrame, Message: err.Error()}})
			}
			return err
		}
		reply := s.handle(req)
		if err := WriteFrame(out, reply); err != nil {
			return err
		}
	}
}
