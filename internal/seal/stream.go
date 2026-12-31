package seal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

// A sealed stream: the length (2 bytes) and the sealed form of a key of its own, then pieces of
// pieceSize, each with its tag. The nonce of a piece is its number and whether it is the last one, so
// pieces cannot be moved, left out or cut off.
const pieceSize = 64 << 10

func newPieces(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func nonce(number uint32, last bool) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint32(n[7:], number)
	if last {
		n[11] = 1
	}
	return n
}

type writer struct {
	to     io.Writer
	pieces cipher.AEAD
	number uint32
	buffer []byte
	err    error
}

// Writer encrypts what is written, for a place as Seal does. Close writes the end: without it the
// stream does not open.
func (k *Keys) Writer(to io.Writer, place ...string) (io.WriteCloser, error) {
	key := make([]byte, keySize)
	_, _ = rand.Read(key) // never fails
	pieces, err := newPieces(key)
	if err != nil {
		return nil, err
	}
	sealed := k.Seal(key, place...)
	header := binary.BigEndian.AppendUint16(nil, uint16(len(sealed))) // #nosec G115 -- some 70 bytes
	if _, err := to.Write(append(header, sealed...)); err != nil {
		return nil, err
	}
	return &writer{to: to, pieces: pieces, buffer: make([]byte, 0, pieceSize+pieces.Overhead())}, nil
}

func (w *writer) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 && w.err == nil {
		// a full piece waits: it may be the last one
		if len(w.buffer) == pieceSize {
			w.flush(false)
			continue
		}
		n := min(len(data), pieceSize-len(w.buffer))
		w.buffer = append(w.buffer, data[:n]...)
		data, written = data[n:], written+n
	}
	return written, w.err
}

func (w *writer) flush(last bool) {
	if w.number == math.MaxUint32 {
		w.err = errors.New("the stream is too long")
		return
	}
	piece := w.pieces.Seal(w.buffer[:0], nonce(w.number, last), w.buffer, nil) // #nosec G407 -- the key is used for this stream only
	_, w.err = w.to.Write(piece)
	w.buffer, w.number = w.buffer[:0], w.number+1
}

func (w *writer) Close() error {
	if w.err != nil {
		return w.err
	}
	w.flush(true)
	err := w.err
	w.err = errors.New("the stream is closed")
	return err
}

type reader struct {
	from   io.Reader
	pieces cipher.AEAD
	number uint32
	where  string
	// next is the piece read ahead: whether another one follows tells which one is the last
	next, open []byte
	err        error
}

// Reader decrypts a stream sealed for the same place. All of it is authentic only when io.EOF comes.
func (k *Keys) Reader(from io.Reader, place ...string) (io.Reader, error) {
	where := strings.Join(place, "/")
	length := make([]byte, 2)
	if _, err := io.ReadFull(from, length); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", where, err)
	}
	sealed := make([]byte, binary.BigEndian.Uint16(length))
	if _, err := io.ReadFull(from, sealed); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", where, err)
	}
	key, err := k.Open(sealed, place...)
	if err != nil {
		return nil, err
	}
	pieces, err := newPieces(key)
	if err != nil {
		return nil, err
	}
	r := &reader{from: from, pieces: pieces, where: where}
	if r.next, err = r.piece(); err != nil {
		return nil, err
	}
	return r, nil
}

// piece reads one, nothing at the end.
func (r *reader) piece() ([]byte, error) {
	data := make([]byte, pieceSize+r.pieces.Overhead())
	n, err := io.ReadFull(r.from, data)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return data[:n], err
}

func (r *reader) Read(to []byte) (int, error) {
	for len(r.open) == 0 && r.err == nil {
		r.advance()
	}
	if len(r.open) == 0 {
		return 0, r.err
	}
	n := copy(to, r.open)
	r.open = r.open[n:]
	return n, nil
}

func (r *reader) advance() {
	if r.next == nil {
		r.err = io.EOF
		return
	}
	following, err := r.piece()
	if err != nil {
		r.err = err
		return
	}
	last := len(following) == 0
	if last {
		following = nil
	}
	if r.open, err = r.pieces.Open(r.next[:0], nonce(r.number, last), r.next, nil); err != nil {
		r.open, r.err = nil, fmt.Errorf("%s is damaged", r.where)
		return
	}
	r.next, r.number = following, r.number+1
}
