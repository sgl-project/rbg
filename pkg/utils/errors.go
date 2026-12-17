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
	"fmt"
	"strings"
)

// JoinErrorsOneLine joins the non-nil errors like errors.Join, so errors.Is
// and errors.As still match each of them, but renders them on one line,
// separated by "; ". Use it where the error text ends up in a status condition
// message or an event, which are expected to be a single line. It returns nil
// when all errors are nil. When only one is non-nil it returns that error
// itself if its message is already one line, and otherwise wraps it so the
// message is flattened the same way.
func JoinErrorsOneLine(errs ...error) error {
	var nonNil []error
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		if !strings.Contains(nonNil[0].Error(), "\n") {
			return nonNil[0]
		}
	}
	return &oneLineJoinError{errs: nonNil}
}

// SummarizeErrorsOneLine renders the non-nil errors as the first error's
// message followed by "(and N more <what>)", for a batch where many items can
// fail the same way and one line per failure would grow a status condition
// message or event with the batch size. Like JoinErrorsOneLine, errors.Is and
// errors.As match every error, not only the first, and a multi-line first
// error is flattened. It returns nil when all errors are nil, and the
// JoinErrorsOneLine result for a single error.
func SummarizeErrorsOneLine(errs []error, what string) error {
	var nonNil []error
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}
	if len(nonNil) <= 1 {
		return JoinErrorsOneLine(nonNil...)
	}
	return &summaryError{errs: nonNil, what: what}
}

type summaryError struct {
	errs []error
	what string
}

func (e *summaryError) Error() string {
	return fmt.Sprintf("%s (and %d more %s)", flattenLines(e.errs[0].Error()), len(e.errs)-1, e.what)
}

func (e *summaryError) Unwrap() []error {
	return e.errs
}

// flattenLines renders a multi-line message, such as a wrapped errors.Join,
// on one line.
func flattenLines(msg string) string {
	return strings.ReplaceAll(msg, "\n", "; ")
}

type oneLineJoinError struct {
	errs []error
}

func (e *oneLineJoinError) Error() string {
	msgs := make([]string, len(e.errs))
	for i, err := range e.errs {
		// A wrapped errors.Join renders newline-separated; flatten it too.
		msgs[i] = flattenLines(err.Error())
	}
	return strings.Join(msgs, "; ")
}

func (e *oneLineJoinError) Unwrap() []error {
	return e.errs
}
