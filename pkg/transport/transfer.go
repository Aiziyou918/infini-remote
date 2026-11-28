package transport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// UploadFile performs chunked, resumable, SHA-256 verified file upload over an independent yamux binary stream.
func UploadFile(ctx context.Context, sess *ClientSession, workspace, remotePath, localPath, requestID string, resume, createParents bool) (*protocol.StreamAck, error) {
	st, err := os.Stat(localPath)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("local upload path is a directory: %s", localPath)
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	fullHash := hex.EncodeToString(h.Sum(nil))

	var initRes protocol.TransferInitResult
	err = sess.Call(ctx, "transfer.upload_init", protocol.TransferInitParams{
		RequestID:     requestID,
		Workspace:     workspace,
		Path:          remotePath,
		Size:          st.Size(),
		SHA256:        fullHash,
		Resume:        resume,
		CreateParents: createParents,
	}, &initRes)
	if err != nil {
		return nil, err
	}

	offset := initRes.Offset
	if offset > st.Size() {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	remaining := st.Size() - offset

	stream, _, err := sess.OpenDataStream(protocol.StreamHeader{
		Type:   protocol.StreamUpload,
		Token:  initRes.Token,
		Offset: offset,
		Size:   remaining,
		SHA256: fullHash,
	})
	if err != nil {
		return nil, err
	}
	defer stream.Close()

	if remaining > 0 {
		buf := make([]byte, 32*1024)
		if _, err := io.CopyBuffer(stream, io.LimitReader(f, remaining), buf); err != nil {
			return nil, fmt.Errorf("stream upload bytes: %w", err)
		}
	}

	finalAck, err := ReadStreamAck(stream.BR)
	if err != nil {
		return nil, fmt.Errorf("read upload commit ack: %w", err)
	}
	if !finalAck.OK {
		if finalAck.Error != nil {
			return nil, finalAck.Error
		}
		return nil, fmt.Errorf("upload commit failed")
	}
	return &finalAck, nil
}

// DownloadFile downloads a remote workspace file (or artifact by token) into a temporary file,
// verifies its SHA-256 hash against server metadata, and only publishes localPath on verified match.
func DownloadFile(ctx context.Context, sess *ClientSession, workspace, remotePath, localPath string, resume bool) (*protocol.TransferInitResult, error) {
	var initRes protocol.TransferInitResult
	if err := sess.Call(ctx, "transfer.download_init", protocol.TransferInitParams{
		Workspace: workspace,
		Path:      remotePath,
	}, &initRes); err != nil {
		return nil, err
	}
	if err := downloadByToken(sess, initRes.Token, initRes.Size, initRes.SHA256, localPath, resume); err != nil {
		return nil, err
	}
	return &initRes, nil
}

// DownloadArtifact downloads a registered artifact by artifact_id with strict SHA-256 verification before publishing localPath.
func DownloadArtifact(ctx context.Context, sess *ClientSession, artifactID, localPath string, resume bool) (*protocol.TransferInitResult, error) {
	var initRes protocol.TransferInitResult
	if err := sess.Call(ctx, "artifact.download_init", protocol.ArtifactDownloadParams{
		ArtifactID: artifactID,
	}, &initRes); err != nil {
		return nil, err
	}
	if err := downloadByToken(sess, initRes.Token, initRes.Size, initRes.SHA256, localPath, resume); err != nil {
		return nil, err
	}
	return &initRes, nil
}

func downloadByToken(sess *ClientSession, token string, expectedSize int64, expectedHash, localPath string, resume bool) error {
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return err
	}
	partPath := localPath + ".rwd-part"
	var offset int64
	if resume {
		if st, err := os.Stat(partPath); err == nil && st.Size() < expectedSize {
			offset = st.Size()
		}
	} else {
		_ = os.Remove(partPath)
	}

	stream, ack, err := sess.OpenDataStream(protocol.StreamHeader{
		Type:   protocol.StreamDownload,
		Token:  token,
		Offset: offset,
	})
	if err != nil {
		return err
	}
	defer stream.Close()

	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(partPath, flags, 0644)
	if err != nil {
		return err
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return err
		}
	}

	buf := make([]byte, 32*1024)
	_, copyErr := io.CopyBuffer(f, stream, buf)
	_ = f.Sync()
	_ = f.Close()
	if copyErr != nil {
		return fmt.Errorf("download stream error: %w", copyErr)
	}

	// Verify full file SHA-256 BEFORE publishing localPath!
	verifyFile, err := os.Open(partPath)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, verifyFile)
	_ = verifyFile.Close()
	if err != nil {
		return err
	}
	actualHash := hex.EncodeToString(h.Sum(nil))
	wantHash := expectedHash
	if wantHash == "" {
		wantHash = ack.SHA256
	}
	if wantHash != "" && actualHash != wantHash {
		_ = os.Remove(partPath)
		return protocol.NewError(
			protocol.ErrConflict,
			true,
			protocol.SideEffectNone,
			fmt.Sprintf("downloaded artifact corrupted: sha256=%s expected=%s (bytes=%d); local file NOT published", actualHash, wantHash, n),
			"Retry the download; temporary corrupted file was discarded.",
			map[string]any{"actual_hash": actualHash, "expected_hash": wantHash},
		)
	}
	if expectedSize > 0 && n != expectedSize {
		_ = os.Remove(partPath)
		return protocol.NewError(
			protocol.ErrConflict,
			true,
			protocol.SideEffectNone,
			fmt.Sprintf("downloaded artifact size mismatch: got %d want %d; local file NOT published", n, expectedSize),
			"Retry the download.",
			nil,
		)
	}

	// Publish verified file atomically.
	_ = os.Remove(localPath)
	return os.Rename(partPath, localPath)
}

// DownloadGUIImage fetches a captured screenshot over an independent yamux gui_image stream and verifies its SHA-256.
func DownloadGUIImage(sess *ClientSession, imageToken string) ([]byte, string, error) {
	stream, ack, err := sess.OpenDataStream(protocol.StreamHeader{
		Type:  protocol.StreamGUIImage,
		Token: imageToken,
	})
	if err != nil {
		return nil, "", err
	}
	defer stream.Close()

	data, err := io.ReadAll(stream)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	actual := hex.EncodeToString(sum[:])
	if ack.SHA256 != "" && actual != ack.SHA256 {
		return nil, "", fmt.Errorf("gui image corrupted: got %s want %s", actual, ack.SHA256)
	}
	return data, actual, nil
}
