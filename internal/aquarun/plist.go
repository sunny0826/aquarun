package aquarun

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
)

func parsePlistXML(data []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if start, ok := tok.(xml.StartElement); ok && start.Name.Local == "plist" {
			return decodeNextPlistValue(dec)
		}
	}
}

func decodeNextPlistValue(dec *xml.Decoder) (any, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return decodePlistElement(dec, t)
		case xml.EndElement:
			return nil, io.EOF
		}
	}
}

func decodePlistElement(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		out := map[string]any{}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return out, nil
			case xml.StartElement:
				if t.Name.Local != "key" {
					if _, err := decodePlistElement(dec, t); err != nil {
						return nil, err
					}
					continue
				}
				key, err := readTextElement(dec)
				if err != nil {
					return nil, err
				}
				val, err := decodeNextPlistValue(dec)
				if err != nil {
					return nil, err
				}
				out[key] = val
			}
		}
	case "array":
		var out []any
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return out, nil
			case xml.StartElement:
				val, err := decodePlistElement(dec, t)
				if err != nil {
					return nil, err
				}
				out = append(out, val)
			}
		}
	case "string":
		return readTextElement(dec)
	case "integer":
		raw, err := readTextElement(dec)
		if err != nil {
			return nil, err
		}
		return strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	case "real":
		raw, err := readTextElement(dec)
		if err != nil {
			return nil, err
		}
		return strconv.ParseFloat(strings.TrimSpace(raw), 64)
	case "true":
		return true, dec.Skip()
	case "false":
		return false, dec.Skip()
	default:
		return nil, dec.Skip()
	}
}

func readTextElement(dec *xml.Decoder) (string, error) {
	var buf strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.CharData:
			buf.Write(t)
		case xml.EndElement:
			return buf.String(), nil
		}
	}
}

func escapeXML(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func buildLaunchAgentPlist(label string, programArgs []string, pathEnv, logPath string) []byte {
	var args strings.Builder
	for _, a := range programArgs {
		fmt.Fprintf(&args, "    <string>%s</string>\n", escapeXML(a))
	}
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>LimitLoadToSessionType</key>
  <string>Aqua</string>
  <key>ProgramArguments</key>
  <array>
%s  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>%s</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, escapeXML(label), args.String(), escapeXML(pathEnv), escapeXML(logPath), escapeXML(logPath)))
}
