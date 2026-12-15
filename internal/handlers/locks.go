package handlers

import "ByteBucket/internal/storage"

func lockObjectPath(path string) func() { return storage.LockObjectPath(path) }
