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
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return uploadFromFile(ctx, sess, workspace, remotePath, f, requestID, resume, createParents)
}

// UploadFileFromRoot opens localPath within a caller-authorized directory.
func UploadFileFromRoot(ctx context.Context, sess *ClientSession, workspace, remotePath string, root *os.Root, localPath, requestID string, resume, createParents bool) (*protocol.StreamAck, error) {
	f, err := root.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return uploadFromFile(ctx, sess, workspace, remotePath, f, requestID, resume, createParents)
}

func uploadFromFile(ctx context.Context, sess *ClientSession, workspace, remotePath string, f *os.File, requestID string, resume, createParents bool) (*protocol.StreamAck, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("local upload path must be a regular file")
	}

	h := sha256.New()
	if _, err := io.Copy(h, transferReader{ctx, f}); err != nil {
		return nil, err
	}
	fullHash := hex.EncodeToString(h.Sum(nil))
	if resume && requestID == "" {
		requestID = fullHash
	}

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

	stream, _, err := sess.OpenDataStreamContext(ctx, protocol.StreamHeader{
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

	if _, err := io.CopyN(stream, f, remaining); err != nil {
		return nil, fmt.Errorf("stream upload bytes: %w", err)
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
	return DownloadFileToRoot(ctx, sess, workspace, remotePath, nil, localPath, resume)
}

// DownloadFileToRoot publishes a verified download within a caller-authorized directory.
// A nil root uses the local path's parent as the root after remote initialization.
func DownloadFileToRoot(ctx context.Context, sess *ClientSession, workspace, remotePath string, root *os.Root, localPath string, resume bool) (*protocol.TransferInitResult, error) {
	var initRes protocol.TransferInitResult
	if err := sess.Call(ctx, "transfer.download_init", protocol.TransferInitParams{
		Workspace: workspace,
		Path:      remotePath,
	}, &initRes); err != nil {
		return nil, err
	}
	if err := downloadByToken(ctx, sess, initRes.Token, initRes.Size, initRes.SHA256, root, localPath, resume); err != nil {
		return nil, err
	}
	return &initRes, nil
}

// DownloadArtifact downloads a registered artifact by artifact_id with strict SHA-256 verification before publishing localPath.
func DownloadArtifact(ctx context.Context, sess *ClientSession, artifactID, localPath string, resume bool) (*protocol.TransferInitResult, error) {
	return DownloadArtifactToRoot(ctx, sess, artifactID, nil, localPath, resume)
}

// DownloadArtifactToRoot publishes a verified download within a caller-authorized directory.
// A nil root uses the local path's parent as the root after remote initialization.
func DownloadArtifactToRoot(ctx context.Context, sess *ClientSession, artifactID string, root *os.Root, localPath string, resume bool) (*protocol.TransferInitResult, error) {
	var initRes protocol.TransferInitResult
	if err := sess.Call(ctx, "artifact.download_init", protocol.ArtifactDownloadParams{
		ArtifactID: artifactID,
	}, &initRes); err != nil {
		return nil, err
	}
	if err := downloadByToken(ctx, sess, initRes.Token, initRes.Size, initRes.SHA256, root, localPath, resume); err != nil {
		return nil, err
	}
	return &initRes, nil
}

func openDownloadDir(localPath string) (*os.Root, error) {
	dir := filepath.Dir(localPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	return os.OpenRoot(dir)
}

func downloadByToken(ctx context.Context, sess *ClientSession, token string, expectedSize int64, expectedHash string, root *os.Root, localPath string, resume bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if root == nil {
		var err error
		root, err = openDownloadDir(localPath)
		if err != nil {
			return err
		}
		defer root.Close()
		localPath = filepath.Base(localPath)
	}
	if err := root.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return err
	}
	partPath := localPath + ".rwd-part"
	var offset int64
	if st, err := root.Lstat(partPath); err == nil {
		if !st.Mode().IsRegular() {
			return fmt.Errorf("local partial download must be a regular file")
		}
		if resume && st.Size() <= expectedSize {
			offset = st.Size()
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	stream, ack, err := sess.OpenDataStreamContext(ctx, protocol.StreamHeader{
		Type:   protocol.StreamDownload,
		Token:  token,
		Offset: offset,
	})
	if err != nil {
		return err
	}
	defer stream.Close()

	flags := os.O_CREATE | os.O_RDWR
	if offset == 0 {
		flags |= os.O_TRUNC
	}
	f, err := root.OpenFile(partPath, flags, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(f, transferReader{ctx, stream}); err != nil {
		return fmt.Errorf("download stream error: %w", err)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	h := sha256.New()
	n, err := io.Copy(h, transferReader{ctx, f})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	actualHash := hex.EncodeToString(h.Sum(nil))
	wantHash := expectedHash
	if wantHash == "" {
		wantHash = ack.SHA256
	}
	if wantHash != "" && actualHash != wantHash {
		_ = root.Remove(partPath)
		return protocol.NewError(
			protocol.ErrConflict,
			true,
			protocol.SideEffectNone,
			fmt.Sprintf("downloaded artifact corrupted: sha256=%s expected=%s (bytes=%d); local file NOT published", actualHash, wantHash, n),
			"Retry the download; temporary corrupted file was discarded.",
			map[string]any{"actual_hash": actualHash, "expected_hash": wantHash},
		)
	}
	if n != expectedSize {
		_ = root.Remove(partPath)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	return root.Rename(partPath, localPath)
}

type transferReader struct {
	ctx context.Context
	io.Reader
}

func (r transferReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// DownloadGUIImage fetches a captured screenshot over an independent yamux gui_image stream and verifies its SHA-256.
func DownloadGUIImage(sess *ClientSession, imageToken string) ([]byte, string, error) {
	return DownloadGUIImageContext(context.Background(), sess, imageToken)
}

func DownloadGUIImageContext(ctx context.Context, sess *ClientSession, imageToken string) ([]byte, string, error) {
	stream, ack, err := sess.OpenDataStreamContext(ctx, protocol.StreamHeader{
		Type:  protocol.StreamGUIImage,
		Token: imageToken,
	})
	if err != nil {
		return nil, "", err
	}
	defer stream.Close()

	data, err := io.ReadAll(transferReader{ctx, stream})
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
