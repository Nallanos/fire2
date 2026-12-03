package runtime

import (
	"fmt"
	"io"
	"os"
	"strings"
)

func CopyFile(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source file: %w", err)
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("create destination file: %w", err)
	}
	defer dstFile.Close()

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return fmt.Errorf("copy file contents: %w", err)
	}
	return nil
}

func readHandshake(conn io.Reader) (string, error) {
	var buf [1]byte
	var line strings.Builder

	for buf[0] != '\n' {
		_, err := io.ReadFull(conn, buf[:])
		line.WriteByte(buf[0])
		if err != nil {
			return "", fmt.Errorf("read handshake: %w", err)
		}
	}
	return line.String(), nil
}
