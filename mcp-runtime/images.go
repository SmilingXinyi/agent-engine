package mcpruntime

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"os"
	"strings"

	"github.com/SmilingXinyi/agent-engine/mcp-runtime/protocol"
)

func openImageDirectory(path string) (*os.Root, error) {
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("MCP image directory must be a real directory")
	}
	return os.OpenRoot(path)
}

func imageID(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func saveImage(root *os.Root, data []byte, mimeType string) (protocol.ImageReference, error) {
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil || !strings.HasPrefix(mediaType, "image/") || len(data) == 0 {
		return protocol.ImageReference{}, fmt.Errorf("MCP image must contain data and an image MIME type")
	}
	reference := protocol.ImageReference{ID: imageID(data), MIMEType: mediaType}
	if info, err := root.Lstat(reference.ID); err == nil {
		if !info.Mode().IsRegular() {
			return protocol.ImageReference{}, fmt.Errorf("MCP image %s is not a regular file", reference.ID)
		}
		return reference, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return protocol.ImageReference{}, err
	}
	temporary := ".image-" + rand.Text()
	file, err := root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return protocol.ImageReference{}, err
	}
	defer root.Remove(temporary)
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return protocol.ImageReference{}, err
	}
	if err := root.Rename(temporary, reference.ID); err != nil {
		return protocol.ImageReference{}, err
	}
	directory, err := root.Open(".")
	if err != nil {
		return protocol.ImageReference{}, err
	}
	return reference, errors.Join(directory.Sync(), directory.Close())
}

// ReadImage reads and verifies a locally saved image. Directory entries are
// addressed by image ID, independent of the tool or its working directory.
func (runtime *Runtime) ReadImage(reference protocol.ImageReference) ([]byte, error) {
	if runtime == nil || runtime.images == nil {
		return nil, fmt.Errorf("MCP image directory is unavailable")
	}
	if _, err := hex.DecodeString(reference.ID); len(reference.ID) != sha256.Size*2 || err != nil {
		return nil, fmt.Errorf("invalid MCP image ID")
	}
	info, err := runtime.images.Lstat(reference.ID)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("MCP image %s is not a regular file", reference.ID)
	}
	data, err := runtime.images.ReadFile(reference.ID)
	if err != nil {
		return nil, err
	}
	if imageID(data) != reference.ID {
		return nil, fmt.Errorf("MCP image %s does not match its contents", reference.ID)
	}
	return data, nil
}
