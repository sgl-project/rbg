/*
Copyright 2026 The RBG Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJoinErrorsOneLine(t *testing.T) {
	require.NoError(t, JoinErrorsOneLine())
	require.NoError(t, JoinErrorsOneLine(nil, nil))

	only := errors.New("only")
	require.Same(t, only, JoinErrorsOneLine(nil, only, nil))

	// A lone multi-line error (such as an errors.Join) is flattened too and
	// still matches errors.Is.
	loneA := errors.New("lone a")
	lone := JoinErrorsOneLine(nil, errors.Join(loneA, errors.New("lone b")))
	require.Equal(t, "lone a; lone b", lone.Error())
	require.ErrorIs(t, lone, loneA)

	first := fmt.Errorf("first: %w", fs.ErrNotExist)
	pathErr := &fs.PathError{Op: "open", Path: "/x", Err: fs.ErrPermission}
	nested := errors.Join(errors.New("nested a"), errors.New("nested b"))
	err := JoinErrorsOneLine(first, nil, pathErr, nested)

	require.Equal(t, "first: file does not exist; open /x: permission denied; nested a; nested b", err.Error())
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.ErrorIs(t, err, fs.ErrPermission)
	var target *fs.PathError
	require.ErrorAs(t, err, &target)
	require.Equal(t, "/x", target.Path)
}
