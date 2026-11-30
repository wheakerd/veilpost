package auth

import (
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wheakerd/veilpost/app/backend/internal/backup"
)

// backupDeadline replaces the server's 15-second read and write timeouts
// for the two backup routes, which move up to backup.MaxFileSize. The
// browser waits 330 seconds, longer than the server, so it sees the
// server's answer.
const backupDeadline = 5 * time.Minute

// Before its setup token is valid, a restore request may send tokenBudget
// bytes within tokenDeadline; only then does it get the upload budget.
const (
	tokenBudget   = 16 << 10
	tokenDeadline = 10 * time.Second
	// epilogueLimit bounds what may follow the closing multipart boundary.
	epilogueLimit = 1 << 10
)

// uploadLimits are the ciphertext limit of the file part and the limit of
// the whole request (the file, the two text parts, and the framing).
var uploadLimits = struct{ file, request int64 }{backup.MaxFileSize, backup.MaxFileSize + 64<<10}

// RegisterBackups registers POST /api/backups: create a backup and return
// it as a download.
func (h *Handler) RegisterBackups(group *gin.RouterGroup) {
	group.POST("", h.createBackup)
}

func (h *Handler) createBackup(c *gin.Context) {
	if !h.RequireWrite(c) {
		return
	}
	var input struct {
		Password   string `json:"password"`
		Code       string `json:"code"`
		Passphrase string `json:"passphrase"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF ||
		len(input.Password) > 1024 || len(input.Code) > 128 || len(input.Passphrase) > 1024 {
		c.AbortWithStatusJSON(400, gin.H{"code": "REQUEST_FAILED"})
		return
	}
	controller := http.NewResponseController(c.Writer)
	_ = controller.SetWriteDeadline(time.Now().Add(backupDeadline))
	created, err := h.Service.CreateBackup(c.Request.Context(), h.token(c), input.Password, input.Code, input.Passphrase, h.Build)
	if h.failed(c, err) {
		return
	}
	name := "veilpost-backup-" + created.CreatedAt.UTC().Format("20060102T150405Z") + ".age"
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	c.Header("Content-Length", strconv.Itoa(len(created.Data)))
	c.Data(200, "application/octet-stream", created.Data)
}

// restore is POST /api/auth/setup/restore: a multipart upload whose parts
// are token, passphrase, and backup, in that order. The setup limit is
// charged before anything is read; until the token is valid the request
// gets a small byte and time budget. Then, holding the backup slot until
// the restore ends, the file is decrypted as it streams in, never written
// to disk, and the request must end right after its closing boundary.
func (h *Handler) restore(c *gin.Context) {
	if !h.requireWrite(c, "multipart/form-data") {
		return
	}
	ctx := c.Request.Context()
	if h.failed(c, h.Service.LimitRestore(ctx, c.ClientIP())) {
		return
	}
	controller := http.NewResponseController(c.Writer)
	_ = controller.SetReadDeadline(time.Now().Add(tokenDeadline))
	body := &uploadReader{reader: c.Request.Body, left: tokenBudget}
	c.Request.Body = body
	reader, err := c.Request.MultipartReader()
	if err != nil {
		c.AbortWithStatusJSON(400, gin.H{"code": "REQUEST_FAILED"})
		return
	}
	token, ok := h.textPart(c, reader, body, "token", 128)
	if !ok || h.failed(c, h.Service.CheckRestoreToken(ctx, token)) {
		return
	}
	body.left += uploadLimits.request - tokenBudget
	_ = controller.SetReadDeadline(time.Now().Add(backupDeadline))
	_ = controller.SetWriteDeadline(time.Now().Add(backupDeadline))
	var restored Restored
	answered := false
	err = h.Service.WithBackupSlot(ctx, func() error {
		passphrase, ok := h.textPart(c, reader, body, "passphrase", 1024)
		if !ok {
			answered = true
			return nil
		}
		part, err := reader.NextPart()
		if err != nil || part.FormName() != "backup" {
			h.uploadFailed(c, body, nil)
			answered = true
			return nil
		}
		file := &uploadReader{reader: part, left: uploadLimits.file}
		archive, err := h.Service.DecryptBackup(file, passphrase)
		if file.tooLarge || body.tooLarge {
			return failure("BACKUP_TOO_LARGE", 413)
		}
		if err != nil {
			return err
		}
		// Nothing may follow the file part, and the request must end after
		// at most a short epilogue.
		if _, err := reader.NextPart(); err != io.EOF {
			h.uploadFailed(c, body, file)
			answered = true
			return nil
		}
		if n, err := io.Copy(io.Discard, io.LimitReader(body, epilogueLimit+1)); err != nil || n > epilogueLimit || body.tooLarge {
			h.uploadFailed(c, body, file)
			answered = true
			return nil
		}
		restored, err = h.Service.Restore(ctx, token, archive)
		return err
	})
	if answered || h.failed(c, err) {
		return
	}
	if h.token(c) != "" {
		h.cookie(c, "", -1)
	}
	c.JSON(200, gin.H{
		"createdAt":          restored.CreatedAt.Format(time.RFC3339),
		"schemaVersion":      restored.SchemaVersion,
		"applicationVersion": restored.Application.Version,
	})
}

// textPart reads the next part, which must be the named short text field.
func (h *Handler) textPart(c *gin.Context, reader *multipart.Reader, body *uploadReader, name string, limit int64) (string, bool) {
	part, err := reader.NextPart()
	if err != nil || part.FormName() != name || part.FileName() != "" {
		h.uploadFailed(c, body, nil)
		return "", false
	}
	value, err := io.ReadAll(io.LimitReader(part, limit+1))
	if err != nil || int64(len(value)) > limit {
		h.uploadFailed(c, body, nil)
		return "", false
	}
	return string(value), true
}

func (h *Handler) uploadFailed(c *gin.Context, body, file *uploadReader) {
	if body.tooLarge || (file != nil && file.tooLarge) {
		c.Header("Connection", "close")
		c.AbortWithStatusJSON(413, gin.H{"code": "BACKUP_TOO_LARGE"})
		return
	}
	c.AbortWithStatusJSON(400, gin.H{"code": "REQUEST_FAILED"})
}

// errUploadTooLarge ends a read past an upload budget.
var errUploadTooLarge = errors.New("upload too large")

// uploadReader reads at most left bytes and notes when more were sent,
// because the decryptor reports any read error as an invalid file. Its
// budget can grow once the request has proven its setup token.
type uploadReader struct {
	reader   io.Reader
	left     int64
	tooLarge bool
}

func (u *uploadReader) Read(data []byte) (int, error) {
	if u.left <= 0 {
		// One more byte decides between the end and an oversized upload.
		var probe [1]byte
		n, err := u.reader.Read(probe[:])
		if n > 0 {
			u.tooLarge = true
			return 0, errUploadTooLarge
		}
		return 0, err
	}
	if int64(len(data)) > u.left {
		data = data[:u.left]
	}
	n, err := u.reader.Read(data)
	u.left -= int64(n)
	return n, err
}

func (u *uploadReader) Close() error {
	if closer, ok := u.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
