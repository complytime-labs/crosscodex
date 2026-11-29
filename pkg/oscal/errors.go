package oscal

import "errors"

var (
	ErrInvalidFormat    = errors.New("invalid OSCAL format")
	ErrValidationFailed = errors.New("OSCAL validation failed")
	ErrControlNotFound  = errors.New("control not found")
	ErrParseFailed      = errors.New("failed to parse OSCAL catalog")
	ErrSchemaLoad       = errors.New("failed to load OSCAL schema")
	ErrNoControls       = errors.New("catalog contains no controls")
	// ErrInvalidItems means BuildTree was given items whose IDs or links
	// cannot form a tree; the wrapped message names the item.
	ErrInvalidItems = errors.New("invalid structured items")
	// ErrMappingExport means a job export cannot be turned into a valid OSCAL
	// mapping-collection; the wrapped message says what to change.
	ErrMappingExport = errors.New("oscal mapping export")
)
