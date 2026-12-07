package widget

// Config contains shared config parameters, common to the source and
// destination. If you don't need shared parameters you can entirely remove this
// file.
type Config struct {
	// Store is the name of the in-memory store the source reads from and the
	// destination writes to (see store.go). It stands in for the connection
	// parameters of the system your connector talks to: replace it with them.
	Store string `json:"store" validate:"required"`
}
