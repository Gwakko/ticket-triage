package httpapi

import "errors"

// errNotImplemented is returned by an operation whose use case is not plugged in; the response
// error handler turns it into 501 internal_error.
var errNotImplemented = errors.New("not implemented")
