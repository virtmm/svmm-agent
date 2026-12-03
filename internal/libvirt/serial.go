package libvirt

import "encoding/xml"

// HasSerialConsole reports whether the domain XML defines a pty console, which is
// what libvirt's OpenConsole connects to.
func HasSerialConsole(domainXML string) bool {
	var doc struct {
		Consoles []struct {
			Type string `xml:"type,attr"`
		} `xml:"devices>console"`
		Serials []struct {
			Type string `xml:"type,attr"`
		} `xml:"devices>serial"`
	}
	if err := xml.Unmarshal([]byte(domainXML), &doc); err != nil {
		return false
	}
	for _, c := range doc.Consoles {
		if c.Type == "pty" {
			return true
		}
	}
	// A pty serial port is reachable as the default console too.
	for _, s := range doc.Serials {
		if s.Type == "pty" {
			return true
		}
	}
	return false
}
