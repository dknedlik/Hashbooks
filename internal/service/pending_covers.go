package service

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png" // Register PNG decoder for quarantined cover uploads.
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	// MaxPendingCoverUploadBytes is the maximum accepted raw upload size for a
	// user-submitted cover (2 MiB).
	MaxPendingCoverUploadBytes = 2 << 20

	minPendingCoverDim      = 32
	maxPendingCoverDim      = 4096
	maxPendingCoverPixels   = 16_000_000
	pendingCoverMaxEdge     = 800
	pendingCoverJPEGQuality = 85
)

func parseLowerHexSHA256(s string) ([32]byte, bool) {
	var out [32]byte
	if len(s) != 64 {
		return out, false
	}
	for i := range 32 {
		hi, ok1 := fromLowerHexByte(s[i*2])
		lo, ok2 := fromLowerHexByte(s[i*2+1])
		if !ok1 || !ok2 {
			return [32]byte{}, false
		}
		out[i] = hi<<4 | lo
	}
	if out == [32]byte{} {
		return [32]byte{}, false
	}
	return out, true
}

func fromLowerHexByte(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	default:
		return 0, false
	}
}

func sanitizePendingCoverImage(raw []byte) (jpegBytes []byte, outW, outH int, err error) {
	if len(raw) == 0 {
		return nil, 0, 0, ErrInvalidCover
	}
	if len(raw) > MaxPendingCoverUploadBytes {
		return nil, 0, 0, ErrCoverTooLarge
	}

	isJPEG := len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff
	isPNG := len(raw) >= 8 && string(raw[:8]) == "\x89PNG\r\n\x1a\n"
	if !isJPEG && !isPNG {
		return nil, 0, 0, ErrInvalidCover
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, 0, ErrInvalidCover
	}
	if (isJPEG && format != "jpeg") || (isPNG && format != "png") {
		return nil, 0, 0, ErrInvalidCover
	}
	if cfg.Width < minPendingCoverDim || cfg.Height < minPendingCoverDim ||
		cfg.Width > maxPendingCoverDim || cfg.Height > maxPendingCoverDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxPendingCoverPixels {
		return nil, 0, 0, ErrInvalidCover
	}

	img, decFormat, err := image.Decode(bytes.NewReader(raw))
	if err != nil || decFormat != format {
		return nil, 0, 0, ErrInvalidCover
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < minPendingCoverDim || h < minPendingCoverDim ||
		w > maxPendingCoverDim || h > maxPendingCoverDim ||
		int64(w)*int64(h) > maxPendingCoverPixels {
		return nil, 0, 0, ErrInvalidCover
	}

	var outImg *image.RGBA
	if w > pendingCoverMaxEdge || h > pendingCoverMaxEdge {
		if w >= h {
			outW = pendingCoverMaxEdge
			outH = max(1, (h*pendingCoverMaxEdge+w/2)/w)
		} else {
			outH = pendingCoverMaxEdge
			outW = max(1, (w*pendingCoverMaxEdge+h/2)/h)
		}
		outImg = scalePendingCover(img, outW, outH)
	} else {
		outW, outH = w, h
		outImg = image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(outImg, outImg.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(outImg, outImg.Bounds(), img, b.Min, draw.Over)
	}

	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, outImg, &jpeg.Options{Quality: pendingCoverJPEGQuality}); err != nil {
		return nil, 0, 0, err
	}
	return encoded.Bytes(), outW, outH, nil
}

func scalePendingCover(src image.Image, width, height int) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	srcW, srcH := b.Dx(), b.Dy()
	maxX, maxY := float64(srcW-1), float64(srcH-1)
	dx, dy := float64(srcW)/float64(width), float64(srcH)/float64(height)
	for y := range height {
		sy := min(max((float64(y)+0.5)*dy-0.5, 0), maxY)
		y0f := math.Floor(sy)
		fy := sy - y0f
		y0 := int(y0f) + b.Min.Y
		y1 := min(y0+1, b.Max.Y-1)
		off := y * dst.Stride
		for x := range width {
			sx := min(max((float64(x)+0.5)*dx-0.5, 0), maxX)
			x0f := math.Floor(sx)
			fx := sx - x0f
			x0 := int(x0f) + b.Min.X
			x1 := min(x0+1, b.Max.X-1)
			r0, g0, b0, a0 := src.At(x0, y0).RGBA()
			r1, g1, b1, a1 := src.At(x1, y0).RGBA()
			r2, g2, b2, a2 := src.At(x0, y1).RGBA()
			r3, g3, b3, a3 := src.At(x1, y1).RGBA()
			dst.Pix[off] = blendPendingChannel(r0+65535-a0, r1+65535-a1, r2+65535-a2, r3+65535-a3, fx, fy)
			dst.Pix[off+1] = blendPendingChannel(g0+65535-a0, g1+65535-a1, g2+65535-a2, g3+65535-a3, fx, fy)
			dst.Pix[off+2] = blendPendingChannel(b0+65535-a0, b1+65535-a1, b2+65535-a2, b3+65535-a3, fx, fy)
			dst.Pix[off+3] = 255
			off += 4
		}
	}
	return dst
}

func blendPendingChannel(c0, c1, c2, c3 uint32, fx, fy float64) uint8 {
	top := float64(c0)*(1-fx) + float64(c1)*fx
	bottom := float64(c2)*(1-fx) + float64(c3)*fx
	v := (top*(1-fy) + bottom*fy) / 257
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func (s *Service) pendingCoversDir() string {
	return s.opts.PendingCoversDir
}

// openPendingCoversRoot opens the pending_covers quarantine directory via its
// parent os.Root after Lstat-verifying that pending_covers itself is a real
// directory (never a symlink) and confirming os.SameFile after opening.
func (s *Service) openPendingCoversRoot(create bool) (*os.Root, error) {
	dir := strings.TrimSpace(s.pendingCoversDir())
	if dir == "" {
		return nil, errors.New("pending covers directory is not configured")
	}
	cleanDir := filepath.Clean(dir)
	baseName := filepath.Base(cleanDir)
	parentDir := filepath.Dir(cleanDir)
	if baseName == "" || baseName == "." || baseName == ".." || baseName == string(filepath.Separator) || parentDir == cleanDir {
		return nil, errors.New("invalid pending covers directory path")
	}
	if create {
		if err := os.MkdirAll(parentDir, 0o755); err != nil {
			return nil, err
		}
	}
	parentRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parentRoot.Close() }()

	fi, err := parentRoot.Lstat(baseName)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, os.ErrNotExist
		}
		if mkErr := parentRoot.Mkdir(baseName, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, mkErr
		}
		fi, err = parentRoot.Lstat(baseName)
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, errors.New("pending covers root is not a regular directory")
	}
	root, err := parentRoot.OpenRoot(baseName)
	if err != nil {
		return nil, err
	}
	openedInfo, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !os.SameFile(fi, openedInfo) {
		_ = root.Close()
		return nil, errors.New("pending covers root changed during open")
	}
	return root, nil
}

func (s *Service) withCoverDecodeSlot(fn func()) {
	if s.coverDecodeSem == nil {
		fn()
		return
	}
	s.coverDecodeSem <- struct{}{}
	defer func() { <-s.coverDecodeSem }()
	fn()
}

func (s *Service) userOpenSubmissionCount(userID uint32) int {
	n := 0
	for _, sub := range s.st.ListUserCatalogSubmissions(userID) {
		if sub.Status == model.SubmissionOpen && sub.Kind != model.SubmissionUnverifiedISBNAlias {
			n++
		}
	}
	return n
}

func (s *Service) writePendingCoverFile(userID uint32, shaHex string, data []byte) error {
	root, err := s.openPendingCoversRoot(true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	uidStr := strconv.FormatUint(uint64(userID), 10)
	uidInfo, err := root.Lstat(uidStr)
	if errors.Is(err, os.ErrNotExist) {
		if err := root.Mkdir(uidStr, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		uidInfo, err = root.Lstat(uidStr)
	}
	if err != nil {
		return err
	}
	if uidInfo.Mode()&os.ModeSymlink != 0 || !uidInfo.IsDir() {
		return errors.New("pending cover user path is not a regular directory")
	}
	userRoot, err := root.OpenRoot(uidStr)
	if err != nil {
		return err
	}
	defer func() { _ = userRoot.Close() }()

	openedInfo, err := userRoot.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(uidInfo, openedInfo) {
		return errors.New("pending cover user directory changed during open")
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpName := ".cover-" + hex.EncodeToString(rnd[:]) + ".tmp"
	f, err := userRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = userRoot.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := userRoot.Rename(tmpName, shaHex+".jpg"); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func (s *Service) removePendingCoverFile(userID uint32, sha [32]byte) {
	if s.pendingCoversDir() == "" || userID == 0 || sha == [32]byte{} {
		return
	}
	root, err := s.openPendingCoversRoot(false)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("pending cover cleanup open root failed", "user_id", userID, "err", err)
		}
		return
	}
	defer func() { _ = root.Close() }()

	uidStr := strconv.FormatUint(uint64(userID), 10)
	uidInfo, err := root.Lstat(uidStr)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("pending cover cleanup lstat user dir failed", "user_id", userID, "err", err)
		}
		return
	}
	if uidInfo.Mode()&os.ModeSymlink != 0 || !uidInfo.IsDir() {
		return
	}
	userRoot, err := root.OpenRoot(uidStr)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("pending cover cleanup open user root failed", "user_id", userID, "err", err)
		}
		return
	}
	defer func() { _ = userRoot.Close() }()

	openedInfo, err := userRoot.Stat(".")
	if err != nil || !os.SameFile(uidInfo, openedInfo) {
		return
	}
	fileName := hex.EncodeToString(sha[:]) + ".jpg"
	if err := userRoot.Remove(fileName); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("pending cover cleanup remove failed", "user_id", userID, "file", fileName, "err", err)
	}
}

// removeUserPendingCovers removes <pendingCoversDir>/<userID> safely inside the
// verified non-symlink quarantine root. Missing directories are treated as nil
// so cleanup is idempotent; real filesystem errors are returned to callers.
func (s *Service) removeUserPendingCovers(userID uint32) error {
	if s.pendingCoversDir() == "" || userID == 0 {
		return nil
	}
	root, err := s.openPendingCoversRoot(false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open pending covers root: %w", err)
	}
	defer func() { _ = root.Close() }()

	uidStr := strconv.FormatUint(uint64(userID), 10)
	fi, err := root.Lstat(uidStr)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("lstat pending covers user dir: %w", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		err = root.Remove(uidStr)
	} else {
		err = root.RemoveAll(uidStr)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove pending covers user dir: %w", err)
	}
	return nil
}

// SubmitPendingCover validates, sanitizes, and re-encodes a user-uploaded cover
// into a strictly quarantined JPEG under <pendingCoversDir>/<userID>/<sha256>.jpg
// and records an open SubmissionSubmitCover entry. It NEVER writes to the public
// covers directory and NEVER mutates any global Work or Edition record.
func (s *Service) SubmitPendingCover(userID, workID, editionID uint32, rawBytes []byte, note string) (model.CatalogSubmission, error) {
	if userID == 0 {
		return model.CatalogSubmission{}, ErrInvalid
	}
	if workID == 0 {
		return model.CatalogSubmission{}, ErrNotFound
	}
	if _, err := s.user(userID); err != nil {
		return model.CatalogSubmission{}, err
	}
	if _, _, err := s.catalogForUser(userID, workID, editionID); err != nil {
		return model.CatalogSubmission{}, err
	}
	note = strings.TrimSpace(note)
	if !utf8.ValidString(note) {
		return model.CatalogSubmission{}, ErrInvalid
	}
	if len(rawBytes) == 0 {
		return model.CatalogSubmission{}, ErrInvalidCover
	}
	if len(rawBytes) > MaxPendingCoverUploadBytes {
		return model.CatalogSubmission{}, ErrCoverTooLarge
	}
	// Preliminary quota check before allocating/decoding image pixels so users
	// already at quota cannot burn decode CPU/memory.
	if s.userOpenSubmissionCount(userID) >= store.MaxOpenUserSubmissions {
		return model.CatalogSubmission{}, store.ErrSubmissionLimit
	}

	var (
		jpegBytes  []byte
		outW, outH int
		err        error
	)
	s.withCoverDecodeSlot(func() {
		jpegBytes, outW, outH, err = sanitizePendingCoverImage(rawBytes)
	})
	if err != nil {
		return model.CatalogSubmission{}, err
	}
	sha := sha256.Sum256(jpegBytes)
	shaHex := hex.EncodeToString(sha[:])

	type submitCoverPayload struct {
		Note   string `json:"note,omitempty"`
		Width  int    `json:"width,omitempty"`
		Height int    `json:"height,omitempty"`
		Bytes  int    `json:"bytes,omitempty"`
	}
	payloadJSON := marshalSubmissionPayloadBounded(
		func(maxBytes int, includeOptional bool) any {
			p := submitCoverPayload{
				Width:  outW,
				Height: outH,
				Bytes:  len(jpegBytes),
			}
			if includeOptional && note != "" {
				p.Note = truncateUTF8Bytes(note, maxBytes)
			}
			return p
		},
		submitCoverPayload{Width: outW, Height: outH, Bytes: len(jpegBytes)},
	)

	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return model.CatalogSubmission{}, err
	}
	if err := s.writePendingCoverFile(userID, shaHex, jpegBytes); err != nil {
		return model.CatalogSubmission{}, fmt.Errorf("write pending cover: %w", err)
	}
	now := s.now().Unix()
	sub, err := s.st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             userID,
		Kind:               model.SubmissionSubmitCover,
		Status:             model.SubmissionOpen,
		WorkID:             workID,
		EditionID:          editionID,
		PayloadJSON:        payloadJSON,
		PendingCoverSHA256: sha,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	if err != nil {
		if !s.st.UserOwnsPendingCover(userID, sha) {
			s.removePendingCoverFile(userID, sha)
		}
		return model.CatalogSubmission{}, err
	}
	return sub, nil
}

// OpenPendingCoverFile opens a quarantined pending cover strictly for userID
// after verifying exact 64-lowercase-hex SHA-256 format, open-submission
// ownership via Store.UserOwnsPendingCover, and symlink/FIFO-free pinned access
// via os.OpenRoot. On success, the caller owns closing the returned *os.File.
func (s *Service) OpenPendingCoverFile(userID uint32, shaHex string) (*os.File, os.FileInfo, bool) {
	if userID == 0 || s.pendingCoversDir() == "" {
		return nil, nil, false
	}
	sha, ok := parseLowerHexSHA256(shaHex)
	if !ok {
		return nil, nil, false
	}
	if !s.st.UserOwnsPendingCover(userID, sha) {
		return nil, nil, false
	}

	root, err := s.openPendingCoversRoot(false)
	if err != nil {
		return nil, nil, false
	}
	defer func() { _ = root.Close() }()

	uidStr := strconv.FormatUint(uint64(userID), 10)
	uidInfo, err := root.Lstat(uidStr)
	if err != nil || uidInfo.Mode()&os.ModeSymlink != 0 || !uidInfo.IsDir() {
		return nil, nil, false
	}
	userRoot, err := root.OpenRoot(uidStr)
	if err != nil {
		return nil, nil, false
	}
	defer func() { _ = userRoot.Close() }()

	openedInfo, err := userRoot.Stat(".")
	if err != nil || !os.SameFile(uidInfo, openedInfo) {
		return nil, nil, false
	}
	filename := shaHex + ".jpg"
	f, err := userRoot.OpenFile(filename, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, false
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, false
	}
	lfi, err := userRoot.Lstat(filename)
	if err != nil || !lfi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		_ = f.Close()
		return nil, nil, false
	}
	return f, fi, true
}
