package libvirt

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	lv "libvirt.org/go/libvirt"
)

// Dial opens a real libvirt connection.
func Dial(uri string) (Conn, error) {
	startEventLoop()
	c, err := lv.NewConnect(uri)
	if err != nil {
		return nil, err
	}
	return &realConn{Connect: c}, nil
}

type realConn struct {
	*lv.Connect

	statsMu    sync.Mutex
	statsTried map[string]bool
}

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
func (d *realDomain) ConfigXML() (string, error)    { return d.GetXMLDesc(lv.DOMAIN_XML_INACTIVE) }
func (d *realDomain) Create() error                 { return d.Domain.Create() }
func (d *realDomain) Shutdown() error               { return d.Domain.Shutdown() }
func (d *realDomain) Destroy() error                { return d.Domain.Destroy() }
func (d *realDomain) UpdateDevice(xml string, live bool) error {
	return d.UpdateDeviceFlags(xml, deviceFlags(live))
}
func (d *realDomain) Undefine() error {
	return d.UndefineFlags(lv.DOMAIN_UNDEFINE_MANAGED_SAVE | lv.DOMAIN_UNDEFINE_SNAPSHOTS_METADATA | lv.DOMAIN_UNDEFINE_NVRAM)
}

// Rename changes the name of a shut-off, persistent domain.
func (d *realDomain) Rename(name string) error { return d.Domain.Rename(name, 0) }

func (d *realDomain) Free() error    { return d.Domain.Free() }
func (d *realDomain) Reboot() error  { return d.Domain.Reboot(lv.DOMAIN_REBOOT_DEFAULT) }
func (d *realDomain) Suspend() error { return d.Domain.Suspend() }
func (d *realDomain) Resume() error  { return d.Domain.Resume() }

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
	vol, err := p.StorageVolCreateXML(volumeXML(name, format, capacity, newVolumeOwner(p)), 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = vol.Free() }()
	return vol.GetPath()
}

func (c *realConn) ListVolumes(pool string, limit int) ([]VolumeInfo, bool, error) {
	p, err := c.LookupStoragePoolByName(pool)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = p.Free() }()
	vols, err := p.ListAllStorageVolumes(0)
	if err != nil {
		return nil, false, err
	}
	out := make([]VolumeInfo, 0, len(vols))
	for i := range vols {
		v := &vols[i]
		info := VolumeInfo{}
		info.Name, _ = v.GetName()
		info.Path, _ = v.GetPath()
		if st, err := v.GetInfo(); err == nil {
			info.Capacity, info.Allocation = st.Capacity, st.Allocation
		}
		if desc, err := v.GetXMLDesc(0); err == nil {
			info.Format = volumeFormat(desc)
		}
		_ = v.Free()
		out = append(out, info)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	if limit > 0 && len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// volumeFormat reads <target><format type=...> from a volume's XML.
func volumeFormat(desc string) string {
	var doc struct {
		Target struct {
			Format struct {
				Type string `xml:"type,attr"`
			} `xml:"format"`
		} `xml:"target"`
	}
	_ = xml.Unmarshal([]byte(desc), &doc)
	return doc.Target.Format.Type
}

func (c *realConn) DeleteVolumeByPath(path string) error {

	vol, err := c.LookupStorageVolByPath(path)
	if err != nil {
		return err
	}
	defer func() { _ = vol.Free() }()
	return vol.Delete(0)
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

// volumeOwner is the user and group that make the file of a new volume.
type volumeOwner struct {
	Owner int `xml:"owner"`
	Group int `xml:"group"`
}

// newVolumeOwner is the owner of the directory of an NFS pool, nil for any other pool. An NFS
// server does not let root write (root_squash, its default), so libvirt has to make the file as a
// user that can, and it does that only for a volume that names its owner.
func newVolumeOwner(p *lv.StoragePool) *volumeOwner {
	desc, err := p.GetXMLDesc(0)
	if err != nil {
		return nil // the creation itself says what is wrong
	}
	return ownerOfPool(desc)
}

func ownerOfPool(desc string) *volumeOwner {
	var pool struct {
		Type  string       `xml:"type,attr"`
		Owner *volumeOwner `xml:"target>permissions"`
	}
	if xml.Unmarshal([]byte(desc), &pool) != nil || pool.Type != "netfs" || pool.Owner == nil || pool.Owner.Owner <= 0 {
		return nil
	}
	return pool.Owner
}

// volumeXML describes a new volume. Names are validated by domainxml, and the
// XML is built with the encoder so nothing needs escaping by hand.
func volumeXML(name, format string, capacity uint64, owner *volumeOwner) string {
	type target struct {
		Format struct {
			Type string `xml:"type,attr"`
		} `xml:"format"`
		Owner *volumeOwner `xml:"permissions"`
	}
	vol := struct {
		XMLName  xml.Name `xml:"volume"`
		Name     string   `xml:"name"`
		Capacity struct {
			Unit  string `xml:"unit,attr"`
			Value uint64 `xml:",chardata"`
		} `xml:"capacity"`
		Allocation *uint64 `xml:"allocation"`
		Target     target  `xml:"target"`
	}{Name: name}
	vol.Capacity.Unit, vol.Capacity.Value = "B", capacity
	vol.Target.Format.Type = format
	if vol.Target.Owner = owner; owner != nil {
		vol.Allocation = new(uint64) // libvirt reserves the space of a raw volume as root
	}
	out, _ := xml.Marshal(vol)
	return string(out)
}

func (c *realConn) DomainCapabilities(arch, machine string) (string, error) {
	return c.GetDomainCapabilities("", arch, machine, "", 0)
}

// memoryStatsPeriod is how often (s) the guest's balloon driver reports memory
// statistics. Without it there is no "usable" memory and so no memory usage.
const memoryStatsPeriod = 10

// DomainStats samples the running domains. The first time a domain is seen it asks
// libvirt for balloon statistics; if that fails (no balloon device) it is not tried
// again, and the domain reports CPU usage only.
func (c *realConn) DomainStats() ([]DomainStat, error) {
	all, err := c.GetAllDomainStats(nil,
		lv.DOMAIN_STATS_STATE|lv.DOMAIN_STATS_BALLOON|lv.DOMAIN_STATS_VCPU,
		lv.CONNECT_GET_ALL_DOMAINS_STATS_RUNNING)
	if err != nil {
		return nil, err
	}
	out := make([]DomainStat, 0, len(all))
	for i := range all {
		st := &all[i]
		uuid, err := st.Domain.GetUUIDString()
		if err == nil {
			c.enableMemoryStats(uuid, st.Domain)
			out = append(out, toDomainStat(uuid, st))
		}
		_ = st.Domain.Free()
	}
	return out, nil
}

func toDomainStat(uuid string, st *lv.DomainStats) DomainStat {
	d := DomainStat{UUID: uuid}
	for _, v := range st.Vcpu {
		if v.TimeSet {
			d.VcpuTimes = append(d.VcpuTimes, v.Time)
		}
	}
	if b := st.Balloon; b != nil {
		d.BalloonCurrent, d.BalloonCurrentSet = b.Current, b.CurrentSet
		d.BalloonUsable, d.BalloonUsableSet = b.Usable, b.UsableSet
	}
	return d
}

func (c *realConn) enableMemoryStats(uuid string, d *lv.Domain) {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	if c.statsTried == nil {
		c.statsTried = map[string]bool{}
	}
	if c.statsTried[uuid] {
		return
	}
	c.statsTried[uuid] = true
	_ = d.SetMemoryStatsPeriod(memoryStatsPeriod, lv.DOMAIN_MEM_LIVE)
}

func (c *realConn) ListNetworks() ([]NetworkInfo, error) {
	nets, err := c.ListAllNetworks(0)
	if err != nil {
		return nil, err
	}
	out := make([]NetworkInfo, 0, len(nets))
	for i := range nets {
		n := &nets[i]
		info := NetworkInfo{}
		info.Name, _ = n.GetName()
		info.UUID, _ = n.GetUUIDString()
		info.Active, _ = n.IsActive()
		info.Persistent, _ = n.IsPersistent()
		info.Autostart, _ = n.GetAutostart()
		info.XML, _ = n.GetXMLDesc(0)
		if info.Active {
			if leases, err := n.GetDHCPLeases(); err == nil {
				for _, l := range leases {
					info.Leases = append(info.Leases, LeaseInfo{MAC: l.Mac, IP: l.IPaddr, Hostname: l.Hostname, Expires: l.ExpiryTime})
				}
			}
		}
		_ = n.Free()
		out = append(out, info)
	}
	return out, nil
}

func (c *realConn) ListStoragePools() ([]PoolInfo, error) {
	pools, err := c.ListAllStoragePools(0)
	if err != nil {
		return nil, err
	}
	out := make([]PoolInfo, 0, len(pools))
	for i := range pools {
		p := &pools[i]
		info := PoolInfo{}
		info.Name, _ = p.GetName()
		info.UUID, _ = p.GetUUIDString()
		info.Active, _ = p.IsActive()
		info.Persistent, _ = p.IsPersistent()
		info.Autostart, _ = p.GetAutostart()
		info.XML, _ = p.GetXMLDesc(0)
		if info.Active {
			if st, err := p.GetInfo(); err == nil {
				info.Capacity, info.Allocation, info.Available = st.Capacity, st.Allocation, st.Available
			}
			if n, err := p.NumOfStorageVolumes(); err == nil && n > 0 {
				info.VolumeCount = uint32(n)
			}
		}
		_ = p.Free()
		out = append(out, info)
	}
	return out, nil
}

type realNetwork struct{ *lv.Network }

func (n *realNetwork) Active() (bool, error)      { return n.IsActive() }
func (n *realNetwork) Start() error               { return n.Create() }
func (n *realNetwork) Stop() error                { return n.Destroy() }
func (n *realNetwork) Delete() error              { return n.Undefine() }
func (n *realNetwork) SetAutostart(on bool) error { return n.Network.SetAutostart(on) }
func (n *realNetwork) Free() error                { return n.Network.Free() }

func (c *realConn) DefineNetwork(xml string) (Network, error) {
	n, err := c.NetworkDefineXML(xml)
	if err != nil {
		return nil, err
	}
	return &realNetwork{n}, nil
}

func (c *realConn) LookupNetwork(name string) (Network, error) {
	n, err := c.LookupNetworkByName(name)
	if err != nil {
		return nil, err
	}
	return &realNetwork{n}, nil
}

func deviceFlags(live bool) lv.DomainDeviceModifyFlags {
	flags := lv.DOMAIN_DEVICE_MODIFY_CONFIG
	if live {
		flags |= lv.DOMAIN_DEVICE_MODIFY_LIVE
	}
	return flags
}

func (d *realDomain) AttachDevice(xml string, live bool) error {
	return d.AttachDeviceFlags(xml, deviceFlags(live))
}

func (d *realDomain) DetachDevice(xml string, live bool) error {
	if live {
		return d.DetachDeviceFlags(xml, lv.DOMAIN_DEVICE_MODIFY_LIVE)
	}
	return d.DetachDeviceFlags(xml, lv.DOMAIN_DEVICE_MODIFY_CONFIG)
}

type realPool struct{ *lv.StoragePool }

func (p *realPool) Active() (bool, error)      { return p.IsActive() }
func (p *realPool) Start() error               { return p.Create(0) }
func (p *realPool) Build() error               { return p.StoragePool.Build(lv.STORAGE_POOL_BUILD_NEW) }
func (p *realPool) Stop() error                { return p.Destroy() }
func (p *realPool) Undefine() error            { return p.StoragePool.Undefine() }
func (p *realPool) SetAutostart(on bool) error { return p.StoragePool.SetAutostart(on) }
func (p *realPool) Refresh() error             { return p.StoragePool.Refresh(0) }
func (p *realPool) Free() error                { return p.StoragePool.Free() }

func (p *realPool) DeleteVolumes() error {
	vols, err := p.ListAllStorageVolumes(0)
	if err != nil {
		return err
	}
	var first error
	for i := range vols {
		if err := vols[i].Delete(0); err != nil && first == nil {
			first = err
		}
		_ = vols[i].Free()
	}
	return first
}

func (p *realPool) Type() (string, error) {
	desc, err := p.GetXMLDesc(0)
	if err != nil {
		return "", err
	}
	var doc struct {
		Type string `xml:"type,attr"`
	}
	if err := xml.Unmarshal([]byte(desc), &doc); err != nil {
		return "", err
	}
	return doc.Type, nil
}

func (p *realPool) TargetPath() (string, error) {
	desc, err := p.GetXMLDesc(0)
	if err != nil {
		return "", err
	}
	var doc struct {
		Path string `xml:"target>path"`
	}
	if err := xml.Unmarshal([]byte(desc), &doc); err != nil {
		return "", err
	}
	return doc.Path, nil
}

func (c *realConn) DefinePool(xmlDesc string) (StoragePool, error) {
	p, err := c.StoragePoolDefineXML(xmlDesc, 0)
	if err != nil {
		return nil, err
	}
	return &realPool{p}, nil
}

func (c *realConn) LookupPool(name string) (StoragePool, error) {
	p, err := c.LookupStoragePoolByName(name)
	if err != nil {
		return nil, err
	}
	return &realPool{p}, nil
}

func (c *realConn) ListNodeDevices() ([]string, error) {
	devs, err := c.ListAllNodeDevices(lv.CONNECT_LIST_NODE_DEVICES_CAP_PCI_DEV)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(devs))
	for i := range devs {
		if x, err := devs[i].GetXMLDesc(0); err == nil {
			out = append(out, x)
		}
		_ = devs[i].Free()
	}
	return out, nil
}

func (d *realDomain) InterfaceAddresses(source string) ([]GuestInterface, error) {
	var src lv.DomainInterfaceAddressesSource
	switch source {
	case SourceAgent:
		src = lv.DOMAIN_INTERFACE_ADDRESSES_SRC_AGENT
	case SourceLease:
		src = lv.DOMAIN_INTERFACE_ADDRESSES_SRC_LEASE
	case SourceARP:
		src = lv.DOMAIN_INTERFACE_ADDRESSES_SRC_ARP
	default:
		return nil, fmt.Errorf("unknown address source %q", source)
	}
	ifs, err := d.ListAllInterfaceAddresses(src)
	if err != nil {
		return nil, err
	}
	out := make([]GuestInterface, 0, len(ifs))
	for _, i := range ifs {
		gi := GuestInterface{Name: i.Name, MAC: i.Hwaddr}
		for _, a := range i.Addrs {
			gi.Addrs = append(gi.Addrs, GuestAddress{IP: a.Addr, Prefix: uint32(a.Prefix), IPv6: a.Type == lv.IP_ADDR_TYPE_IPV6})
		}
		out = append(out, gi)
	}
	return out, nil
}

func (d *realDomain) BlockResize(path string, size uint64) error {
	return d.Domain.BlockResize(path, size, lv.DOMAIN_BLOCK_RESIZE_BYTES)
}

func (c *realConn) CreateBackedVolume(pool, name, format string, capacity uint64, backing string) (string, error) {
	p, err := c.LookupStoragePoolByName(pool)
	if err != nil {
		return "", err
	}
	defer func() { _ = p.Free() }()
	back, err := p.LookupStorageVolByName(backing)
	if err != nil {
		return "", err
	}
	defer func() { _ = back.Free() }()
	backPath, err := back.GetPath()
	if err != nil {
		return "", err
	}
	desc, err := back.GetXMLDesc(0)
	if err != nil {
		return "", err
	}
	vol, err := p.StorageVolCreateXML(backedVolumeXML(name, format, capacity, backPath, volumeFormat(desc), newVolumeOwner(p)), 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = vol.Free() }()
	return vol.GetPath()
}

// backedVolumeXML describes a new volume that overlays the image at backing.
func backedVolumeXML(name, format string, capacity uint64, backing, backingFormat string, owner *volumeOwner) string {
	type fmtAttr struct {
		Type string `xml:"type,attr"`
	}
	vol := struct {
		XMLName  xml.Name `xml:"volume"`
		Name     string   `xml:"name"`
		Capacity struct {
			Unit  string `xml:"unit,attr"`
			Value uint64 `xml:",chardata"`
		} `xml:"capacity"`
		Target struct {
			Format fmtAttr      `xml:"format"`
			Owner  *volumeOwner `xml:"permissions"`
		} `xml:"target"`
		Backing struct {
			Path   string  `xml:"path"`
			Format fmtAttr `xml:"format"`
		} `xml:"backingStore"`
	}{Name: name}
	vol.Capacity.Unit, vol.Capacity.Value = "B", capacity
	vol.Target.Format.Type, vol.Target.Owner = format, owner
	vol.Backing.Path, vol.Backing.Format.Type = backing, backingFormat
	out, _ := xml.Marshal(vol)
	return string(out)
}

func (c *realConn) ResizeVolume(pool, name string, capacity uint64) error {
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
	return vol.Resize(capacity, 0)
}

func (c *realConn) CloneVolume(pool, name, newPool, newName, format string) (string, error) {
	src, err := c.LookupStoragePoolByName(pool)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Free() }()
	dst := src
	if newPool != pool {
		if dst, err = c.LookupStoragePoolByName(newPool); err != nil {
			return "", err
		}
		defer func() { _ = dst.Free() }()
	}
	if active, err := dst.IsActive(); err == nil && !active {
		return "", fmt.Errorf("storage pool %q is not active", newPool)
	}
	from, err := src.LookupStorageVolByName(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = from.Free() }()
	info, err := from.GetInfo()
	if err != nil {
		return "", err
	}
	vol, err := dst.StorageVolCreateXMLFrom(volumeXML(newName, format, info.Capacity, newVolumeOwner(dst)), from, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = vol.Free() }()
	return vol.GetPath()
}

// Autostart, Persistent, MaxMemory, Vcpus, SnapshotCount and Snapshots make realDomain a
// domainDetails.
func (d *realDomain) Autostart() (bool, error)   { return d.GetAutostart() }
func (d *realDomain) Persistent() (bool, error)  { return d.IsPersistent() }
func (d *realDomain) MaxMemory() (uint64, error) { return d.GetMaxMemory() }

func (d *realDomain) Vcpus(live, maximum bool) (int, error) {
	flags := lv.DOMAIN_VCPU_CONFIG
	if live {
		flags = lv.DOMAIN_VCPU_LIVE
	}
	if maximum {
		flags |= lv.DOMAIN_VCPU_MAXIMUM
	}
	n, err := d.GetVcpusFlags(flags)
	return int(n), err
}

func (d *realDomain) SnapshotCount() (int, error) { return d.SnapshotNum(0) }

func (d *realDomain) Snapshots() ([]SnapshotInfo, error) {
	snaps, err := d.ListAllSnapshots(0)
	if err != nil {
		return nil, err
	}
	out := make([]SnapshotInfo, 0, len(snaps))
	for i := range snaps {
		s := &snaps[i]
		info := SnapshotInfo{}
		info.Name, _ = s.GetName()
		info.XML, _ = s.GetXMLDesc(0)
		info.Current, _ = s.IsCurrent(0)
		_ = s.Free()
		out = append(out, info)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// CellsFreeMemory makes realConn a cellsConn: the free memory of NUMA cells, in bytes.
func (c *realConn) CellsFreeMemory(start, max int) ([]uint64, error) {
	return c.GetCellsFreeMemory(start, max)
}

// CreateSnapshot, SnapshotXML, RevertSnapshot and DeleteSnapshot make realDomain a
// snapshotDomain.
func (d *realDomain) CreateSnapshot(xml string, flags lv.DomainSnapshotCreateFlags) error {
	s, err := d.CreateSnapshotXML(xml, flags)
	if err != nil {
		return err
	}
	return s.Free()
}

func (d *realDomain) SnapshotXML(name string) (string, error) {
	return withSnapshot(d, name, func(s *lv.DomainSnapshot) (string, error) { return s.GetXMLDesc(0) })
}

func (d *realDomain) RevertSnapshot(name string, flags lv.DomainSnapshotRevertFlags) error {
	_, err := withSnapshot(d, name, func(s *lv.DomainSnapshot) (string, error) { return "", s.RevertToSnapshot(flags) })
	return err
}

func (d *realDomain) DeleteSnapshot(name string, flags lv.DomainSnapshotDeleteFlags) error {
	_, err := withSnapshot(d, name, func(s *lv.DomainSnapshot) (string, error) { return "", s.Delete(flags) })
	return err
}

func withSnapshot(d *realDomain, name string, fn func(*lv.DomainSnapshot) (string, error)) (string, error) {
	s, err := d.SnapshotLookupByName(name, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = s.Free() }()
	return fn(s)
}

// mayHold says whether a refresh of the pool can make the volume at path appear. The volumes of a
// directory pool are the files right in its directory; those of the other pools are devices.
func mayHold(poolXML, path string) bool {
	var def struct {
		Type   string `xml:"type,attr"`
		Target string `xml:"target>path"`
	}
	if xml.Unmarshal([]byte(poolXML), &def) != nil {
		return false
	}
	return filepath.Clean(def.Target) == filepath.Dir(path) ||
		strings.HasPrefix(path, "/dev/") && !slices.Contains(filePoolTypes, def.Type)
}

// VolumeAt finds the pool volume at path. A miss refreshes the active pools that may hold it once
// and looks again: a file copied in behind libvirt's back appears after a refresh. The other pools
// are left alone, because one on storage that hangs would stop the agent.
func (c *realConn) VolumeAt(path string) (VolumeRef, error) {
	vol, err := c.LookupStorageVolByPath(path)
	if err != nil && isNoStorage(err) {
		if pools, lerr := c.ListAllStoragePools(lv.CONNECT_LIST_STORAGE_POOLS_ACTIVE); lerr == nil {
			for i := range pools {
				if desc, derr := pools[i].GetXMLDesc(0); derr == nil && mayHold(desc, path) {
					_ = pools[i].Refresh(0)
				}
				_ = pools[i].Free()
			}
		}
		vol, err = c.LookupStorageVolByPath(path)
	}
	if err != nil {
		return VolumeRef{}, err
	}
	defer func() { _ = vol.Free() }()
	ref := VolumeRef{Path: path}
	if p, err := vol.LookupPoolByVolume(); err == nil {
		ref.Pool, _ = p.GetName()
		_ = p.Free()
	}
	desc, err := vol.GetXMLDesc(0)
	if err != nil {
		return VolumeRef{}, err
	}
	var doc struct {
		Backing struct {
			Path string `xml:"path"`
		} `xml:"backingStore"`
	}
	if err := xml.Unmarshal([]byte(desc), &doc); err != nil {
		return VolumeRef{}, err
	}
	ref.Backing = doc.Backing.Path
	return ref, nil
}
