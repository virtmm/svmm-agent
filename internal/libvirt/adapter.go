package libvirt

import (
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
		out[i] = &realDomain{&doms[i]}
	}
	return out, nil
}

func (c *realConn) LookupDomain(uuid string) (Domain, error) {
	d, err := c.LookupDomainByUUIDString(uuid)
	if err != nil {
		return nil, err
	}
	return &realDomain{d}, nil
}

type realDomain struct{ *lv.Domain }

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
