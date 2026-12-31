//go:build linux

/**
 * Copyright 2025 Advanced Micro Devices, Inc.  All rights reserved.
 *
 *  Licensed under the Apache License, Version 2.0 (the "License");
 *  you may not use this file except in compliance with the License.
 *  You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 *  Unless required by applicable law or agreed to in writing, software
 *  distributed under the License is distributed on an "AS IS" BASIS,
 *  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  See the License for the specific language governing permissions and
 *  limitations under the License.
**/

package runtime

import (
	"errors"
	"fmt"
	"os"
	"sync"
)

// varsFile holds the Ansible variables of one run, credentials included. The
// signal handler can remove it while the main goroutine writes it, so the lock
// and the removed flag prevent a write after the cleanup.
type varsFile struct {
	path    string
	mu      sync.Mutex
	created bool
	removed bool
}

func (f *varsFile) write(data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removed {
		return errors.New("the run is already stopping")
	}
	// O_EXCL keeps an existing file and does not follow a symbolic link.
	file, err := os.OpenFile(f.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	f.created = true
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

// remove only warns on failure, so that the exit code of the run stays the same.
func (f *varsFile) remove() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = true
	if !f.created {
		return
	}
	if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "Warning: failed to remove %s, which contains credentials. Delete it manually: %v\n", f.path, err)
	}
}
