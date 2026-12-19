package operatortool

import "encoding/json"

const StorageWarningField = "storage_warning"

func WithStorageWarning(content, warning json.RawMessage, limit int) json.RawMessage {
	if len(warning) == 0 {
		return content
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(content, &object) != nil || object == nil {
		return content
	}
	object[StorageWarningField] = warning
	decorated, err := json.Marshal(object)
	if err != nil || len(decorated) > limit {
		return content
	}
	return decorated
}

func CarryStorageWarning(original, replacement json.RawMessage, limit int) json.RawMessage {
	var source map[string]json.RawMessage
	if json.Unmarshal(original, &source) != nil {
		return replacement
	}
	return WithStorageWarning(replacement, source[StorageWarningField], limit)
}
