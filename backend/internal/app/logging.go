package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

type rotatingLog struct {
	mu   sync.Mutex
	file *os.File
	path string
	size int64
}

func LogOutput() (io.Writer, func(), error) {
	directory := os.Getenv("LOG_DIR")
	if directory == "" {
		directory = "/logs"
	}
	info, err := os.Stat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return os.Stdout, func() {}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("log path %q is not a directory", directory)
	}
	path := filepath.Join(directory, "immich-gpt.log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, nil, err
	}
	info, err = file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	writer := &rotatingLog{file: file, path: path, size: info.Size()}
	return io.MultiWriter(os.Stdout, writer), func() {
		writer.mu.Lock()
		defer writer.mu.Unlock()
		if err := writer.file.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "Could not close log file:", err)
		}
	}, nil
}

func (w *rotatingLog) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.size+int64(len(data)) > 10*1024*1024 {
		if err := w.file.Close(); err != nil {
			return 0, err
		}
		if err := os.Remove(w.path + ".5"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		for i := 4; i >= 1; i-- {
			if err := os.Rename(fmt.Sprintf("%s.%d", w.path, i), fmt.Sprintf("%s.%d", w.path, i+1)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
		}
		if err := os.Rename(w.path, w.path+".1"); err != nil {
			return 0, err
		}
		file, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return 0, err
		}
		w.file = file
		w.size = 0
	}
	n, err := w.file.Write(data)
	w.size += int64(n)
	return n, err
}
