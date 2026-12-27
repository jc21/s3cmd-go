package s3cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Exit codes, patterned on sysexits.h. Identical to upstream S3/ExitCodes.py.
const (
	exOK                = 0
	exGeneral           = 1
	exPartial           = 2
	exServerMoved       = 10
	exServerError       = 11
	exNotFound          = 12
	exConflict          = 13
	exPrecondition      = 14
	exService           = 15
	exUsage             = 64
	exDataErr           = 65
	exSoftware          = 70
	exOSErr             = 71
	exOSFile            = 72
	exIOErr             = 74
	exTempFail          = 75
	exAccessDenied      = 77
	exConfig            = 78
	exConnectionRefused = 111
	exBreak             = 130
)

// exitScoreboard picks the best return code for a batch of operations.
type exitScoreboard struct{ success, notfound, failed int }

func (s *exitScoreboard) rc() int {
	switch {
	case s.success > 0 && s.failed > 0:
		return exPartial
	case s.success > 0 && s.notfound == 0:
		return exOK
	case s.success == 0 && s.failed == 0 && s.notfound > 0:
		return exNotFound
	}
	return exGeneral
}

type (
	parameterError   struct{ msg string }
	invalidFileError struct{ msg string }
	uploadError      struct{ msg string }
	downloadError    struct{ msg string }
	requestError     struct{ msg string }
	responseError    struct{ msg string }
	// valueError covers conditions upstream treats as unexpected errors.
	valueError struct{ msg string }
	// exitError terminates the program with a code; everything worth saying
	// was already logged.
	exitError struct{ code int }
)

func (e *parameterError) Error() string   { return e.msg }
func (e *invalidFileError) Error() string { return e.msg }
func (e *uploadError) Error() string      { return e.msg }
func (e *downloadError) Error() string    { return e.msg }
func (e *requestError) Error() string     { return e.msg }
func (e *responseError) Error() string    { return e.msg }
func (e *valueError) Error() string       { return e.msg }
func (e *exitError) Error() string        { return fmt.Sprintf("exit %d", e.code) }

func paramErr(f string, a ...any) error    { return &parameterError{fmt.Sprintf(f, a...)} }
func fileErr(f string, a ...any) error     { return &invalidFileError{fmt.Sprintf(f, a...)} }
func uploadErr(f string, a ...any) error   { return &uploadError{fmt.Sprintf(f, a...)} }
func downloadErr(f string, a ...any) error { return &downloadError{fmt.Sprintf(f, a...)} }
func requestErr(f string, a ...any) error  { return &requestError{fmt.Sprintf(f, a...)} }
func responseErr(f string, a ...any) error { return &responseError{fmt.Sprintf(f, a...)} }
func valueErr(f string, a ...any) error    { return &valueError{fmt.Sprintf(f, a...)} }

// errInterrupted is returned by requests cancelled through Control-C.
var errInterrupted = errors.New("interrupted")

func isErr[T error](err error) bool {
	var t T
	return errors.As(err, &t)
}

// s3Error is an error response from the S3 (or CloudFront) server.
type s3Error struct {
	status     int
	reason     string
	code       string
	message    string
	resource   string
	cloudfront bool
}

func newS3Error(r *response) *s3Error {
	e := &s3Error{status: r.status, reason: r.reason}
	debugf("S3Error: %d (%s)", e.status, e.reason)
	for _, h := range r.headers.keys() {
		debugf("HttpHeader: %s: %s", h, r.headers[h])
	}
	if len(r.data) == 0 {
		return e
	}
	tree, err := getTreeFromXML(r.data)
	if err != nil {
		debugf("Not an XML response")
		return e
	}
	node := tree
	if node.tag != tagError {
		node = tree.find(".//Error")
	}
	if node == nil {
		errorf("Error parsing xml: Malformed error XML returned from remote server..  ErrorXML: %s", bytesRepr(r.data))
		return e
	}
	for _, c := range node.children {
		debugf("ErrorXML: %s: %s", c.tag, pyRepr(c.text))
		switch c.tag {
		case "Code":
			e.code = c.text
		case "Message":
			e.message = c.text
		case "Resource":
			e.resource = c.text
		}
	}
	return e
}

func (e *s3Error) Error() string {
	name := e.code
	if name == "" {
		name = e.reason
	}
	s := fmt.Sprintf("%d (%s)", e.status, name)
	if e.message != "" {
		s += ": " + e.message
	}
	return s
}

func (e *s3Error) exitCode() int {
	switch e.status {
	case 301, 307:
		return exServerMoved
	case 400, 405, 411, 416, 417, 501, 504:
		return exServerError
	case 403:
		return exAccessDenied
	case 404:
		return exNotFound
	case 409:
		return exConflict
	case 412:
		return exPrecondition
	case 429, 503:
		return exService
	}
	return exSoftware
}

func asS3Error(err error) *s3Error {
	if e, ok := errors.AsType[*s3Error](err); ok {
		return e
	}
	return nil
}

var s3Codes = map[string]string{
	"NoSuchBucket":        "Bucket '%s' does not exist",
	codeAccessDenied:      "Access to bucket '%s' was denied",
	"BucketAlreadyExists": "Bucket '%s' already exists",
}

// logS3Code prints the friendly explanation for well known error codes and
// passes the error through.
func logS3Code(err error, bucket string) error {
	if e := asS3Error(err); e != nil {
		if f, ok := s3Codes[e.code]; ok {
			errorf(f, bucket)
		}
	}
	return err
}

func in(s string, list ...string) bool {
	return slices.Contains(list, s)
}

func bytesRepr(b []byte) string { return "b" + pyRepr(strings.ToValidUTF8(string(b), "\ufffd")) }
