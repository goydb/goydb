package handler

import "github.com/gorilla/mux"

// NewRouter returns a router configured as needed by Router.Build. Names in the
// URL may contain encoded slashes, which must not be mistaken for separators.
func NewRouter() *mux.Router {
	return mux.NewRouter().UseEncodedPath()
}
