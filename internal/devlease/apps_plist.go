package devlease

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

type appsPlistValue struct {
	kind string
	text string
	dict map[string]appsPlistValue
}

// appsParsePlist uses encoding/xml's strict, non-expanding entity handling. It
// never fetches a DTD or resolves external entities, and rejects duplicate keys
// instead of silently choosing which application metadata to trust.
func appsParsePlist(source string) (appsPlistValue, error) {
	decoder := xml.NewDecoder(strings.NewReader(source))
	token, err := appsPlistToken(decoder)
	if err != nil {
		return appsPlistValue{}, err
	}
	root, ok := token.(xml.StartElement)
	if !ok || root.Name.Local != "plist" || root.Name.Space != "" {
		return appsPlistValue{}, errors.New("invalid plist root")
	}
	token, err = appsPlistToken(decoder)
	if err != nil {
		return appsPlistValue{}, err
	}
	value, err := appsReadPlistValue(decoder, token, 0)
	if err != nil {
		return appsPlistValue{}, err
	}
	token, err = appsPlistToken(decoder)
	if err != nil {
		return appsPlistValue{}, err
	}
	if end, ok := token.(xml.EndElement); !ok || end.Name != root.Name {
		return appsPlistValue{}, errors.New("invalid plist root contents")
	}
	if _, err := appsPlistToken(decoder); !errors.Is(err, io.EOF) {
		if err != nil {
			return appsPlistValue{}, err
		}
		return appsPlistValue{}, errors.New("unexpected trailing plist contents")
	}
	return value, nil
}

func appsPlistToken(decoder *xml.Decoder) (xml.Token, error) {
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		switch value := token.(type) {
		case xml.Comment, xml.ProcInst, xml.Directive:
			continue
		case xml.CharData:
			if len(bytes.TrimSpace(value)) == 0 {
				continue
			}
		}
		return token, nil
	}
}

func appsReadPlistValue(decoder *xml.Decoder, token xml.Token, depth int) (appsPlistValue, error) {
	start, ok := token.(xml.StartElement)
	if !ok || start.Name.Space != "" || depth > 128 {
		return appsPlistValue{}, errors.New("invalid or excessively nested plist value")
	}
	value := appsPlistValue{kind: start.Name.Local}
	switch value.kind {
	case "dict":
		return appsReadPlistDict(decoder, start, depth)
	case "array":
		return appsReadPlistArray(decoder, start, depth)
	case "string", "key", "integer", "real", "date", "data", "true", "false":
		text, err := appsPlistText(decoder, start)
		value.text = text
		return value, err
	default:
		return appsPlistValue{}, fmt.Errorf("unsupported plist element: %s", value.kind)
	}
}

func appsReadPlistDict(decoder *xml.Decoder, start xml.StartElement, depth int) (appsPlistValue, error) {
	value := appsPlistValue{kind: "dict", dict: make(map[string]appsPlistValue)}
	for {
		token, err := appsPlistToken(decoder)
		if err != nil {
			return appsPlistValue{}, err
		}
		if end, ok := token.(xml.EndElement); ok && end.Name == start.Name {
			return value, nil
		}
		keyStart, ok := token.(xml.StartElement)
		if !ok || keyStart.Name.Local != "key" || keyStart.Name.Space != "" {
			return appsPlistValue{}, errors.New("invalid plist dictionary key")
		}
		key, err := appsPlistText(decoder, keyStart)
		if err != nil {
			return appsPlistValue{}, err
		}
		if _, exists := value.dict[key]; exists {
			return appsPlistValue{}, fmt.Errorf("duplicate plist dictionary key: %s", key)
		}
		token, err = appsPlistToken(decoder)
		if err != nil {
			return appsPlistValue{}, err
		}
		item, err := appsReadPlistValue(decoder, token, depth+1)
		if err != nil {
			return appsPlistValue{}, err
		}
		if item.kind == "key" {
			return appsPlistValue{}, errors.New("invalid plist dictionary value")
		}
		value.dict[key] = item
	}
}

func appsReadPlistArray(decoder *xml.Decoder, start xml.StartElement, depth int) (appsPlistValue, error) {
	for {
		token, err := appsPlistToken(decoder)
		if err != nil {
			return appsPlistValue{}, err
		}
		if end, ok := token.(xml.EndElement); ok && end.Name == start.Name {
			return appsPlistValue{kind: "array"}, nil
		}
		item, err := appsReadPlistValue(decoder, token, depth+1)
		if err != nil {
			return appsPlistValue{}, err
		}
		if item.kind == "key" {
			return appsPlistValue{}, errors.New("invalid plist array value")
		}
	}
}

func appsPlistText(decoder *xml.Decoder, start xml.StartElement) (string, error) {
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err != nil {
			return "", err
		}
		switch value := token.(type) {
		case xml.CharData:
			_, _ = text.Write(value)
		case xml.EndElement:
			if value.Name != start.Name {
				return "", errors.New("invalid plist closing element")
			}
			return text.String(), nil
		case xml.Comment:
		default:
			return "", errors.New("invalid nested plist scalar contents")
		}
	}
}
