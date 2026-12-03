package libvirt

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"

	lv "libvirt.org/go/libvirt"
)

// Dial opens a real libvirt connection.
func Dial(uri string) (Conn, error) {
	c, err := lv.NewConnect(uri)
	if err != nil {
		return nil, err
	}
	return &realConn{c}, nil
}

type realConn struct{ *lv.Connect }

func (c *realConn) IsAlive() (bool, error) { return c.Connect.IsAlive() }

func (c *realConn) Close() error {
	_, err := c.Connect.Close()
	return err
}

func (c *realConn) ListDomains() ([]Domain, error) {
	doms, err := c.ListAllDomains(0)
	if err != nil {
		return nil, err
	}
	out := make([]Domain, len(doms))
	for i := range doms {
		out[i] = &realDomain{Domain: &doms[i], conn: c.Connect}
	}
	return out, nil
}

func (c *realConn) LookupDomain(uuid string) (Domain, error) {
	d, err := c.LookupDomainByUUIDString(uuid)
	if err != nil {
		return nil, err
	}
	return &realDomain{Domain: d, conn: c.Connect}, nil
}

type realDomain struct {
	*lv.Domain
	conn *lv.Connect
}

func (d *realDomain) UUID() (string, error)         { return d.GetUUIDString() }
func (d *realDomain) Name() (string, error)         { return d.GetName() }
func (d *realDomain) Info() (*lv.DomainInfo, error) { return d.GetInfo() }
func (d *realDomain) XML() (string, error)          { return d.GetXMLDesc(0) }
func (d *realDomain) Create() error                 { return d.Domain.Create() }
func (d *realDomain) Shutdown() error               { return d.Domain.Shutdown() }
func (d *realDomain) Destroy() error                { return d.Domain.Destroy() }
func (d *realDomain) Free() error                   { return d.Domain.Free() }
func (d *realDomain) Reboot() error                 { return d.Domain.Reboot(lv.DOMAIN_REBOOT_DEFAULT) }
func (d *realDomain) Suspend() error                { return d.Domain.Suspend() }
func (d *realDomain) Resume() error                 { return d.Domain.Resume() }

// OpenConsole opens the first pty console of the domain. The returned stream
// reads what the guest writes to its serial port and writes to its input.
func (d *realDomain) OpenConsole() (io.ReadWriteCloser, error) {
	st, err := d.conn.NewStream(0)
	if err != nil {
		return nil, err
	}
	if err := d.Domain.OpenConsole("", st, 0); err != nil {
		_ = st.Free()
		return nil, err
	}
	return &consoleStream{st: st}, nil
}

// consoleStream adapts a libvirt stream to io.ReadWriteCloser.
type consoleStream struct{ st *lv.Stream }

func (c *consoleStream) Read(p []byte) (int, error) {
	n, err := c.st.Recv(p)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (c *consoleStream) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		n, err := c.st.Send(p[written:])
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, errors.New("console stream accepted no bytes")
		}
		written += n
	}
	return written, nil
}

// Close ends the stream. Abort wakes a Read that is blocked in another goroutine.
func (c *consoleStream) Close() error {
	_ = c.st.Abort()
	return c.st.Free()
}

func (c *realConn) LookupDomainByName(name string) (Domain, error) {
	d, err := c.Connect.LookupDomainByName(name)
	if err != nil {
		return nil, err
	}
	return &realDomain{Domain: d, conn: c.Connect}, nil
}

func (c *realConn) DefineDomain(xml string) (Domain, error) {
	d, err := c.DomainDefineXML(xml)
	if err != nil {
		return nil, err
	}
	return &realDomain{Domain: d, conn: c.Connect}, nil
}

func (c *realConn) CreateVolume(pool, name, format string, capacity uint64) (string, error) {
	p, err := c.LookupStoragePoolByName(pool)
	if err != nil {
		return "", err
	}
	defer func() { _ = p.Free() }()
	// The pool must be running to hold a new volume.
	if active, err := p.IsActive(); err == nil && !active {
		return "", fmt.Errorf("storage pool %q is not active", pool)
	}
	vol, err := p.StorageVolCreateXML(volumeXML(name, format, capacity), 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = vol.Free() }()
	return vol.GetPath()
}

func (c *realConn) DeleteVolume(pool, name string) error {
	p, err := c.LookupStoragePoolByName(pool)
	if err != nil {
		return err
	}
	defer func() { _ = p.Free() }()
	vol, err := p.LookupStorageVolByName(name)
	if err != nil {
		return err
	}
	defer func() { _ = vol.Free() }()
	return vol.Delete(0)
}

// volumeXML describes a new volume. Names are validated by domainxml, and the
// XML is built with the encoder so nothing needs escaping by hand.
func volumeXML(name, format string, capacity uint64) string {
	type target struct {
		Format struct {
			Type string `xml:"type,attr"`
		} `xml:"format"`
	}
	vol := struct {
		XMLName  xml.Name `xml:"volume"`
		Name     string   `xml:"name"`
		Capacity struct {
			Unit  string `xml:"unit,attr"`
			Value uint64 `xml:",chardata"`
		} `xml:"capacity"`
		Target target `xml:"target"`
	}{Name: name}
	vol.Capacity.Unit, vol.Capacity.Value = "B", capacity
	vol.Target.Format.Type = format
	out, _ := xml.Marshal(vol)
	return string(out)
}
