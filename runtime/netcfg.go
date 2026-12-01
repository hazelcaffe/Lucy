package main

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func findLink(name, mac string) (netlink.Link, error) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if l, err := netlink.LinkByName(name); err == nil {
			return l, nil
		}
		if mac != "" {
			links, _ := netlink.LinkList()
			for _, l := range links {
				if strings.EqualFold(l.Attrs().HardwareAddr.String(), mac) {
					netlink.LinkSetDown(l)
					if err := netlink.LinkSetName(l, name); err == nil {
						return netlink.LinkByName(name)
					}
					return l, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("interface %s (%s) not found", name, mac)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func setupNetwork(cfg *RunConfig) error {
	if lo, err := netlink.LinkByName("lo"); err == nil {
		netlink.LinkSetUp(lo)
	}
	var errs []string
	for _, ifc := range cfg.Net.Ifaces {
		link, err := findLink(ifc.Name, ifc.MAC)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if ifc.MTU > 0 {
			netlink.LinkSetMTU(link, ifc.MTU)
		}
		// static addressing like docker: no SLAAC / RA surprises
		os.WriteFile("/proc/sys/net/ipv6/conf/"+ifc.Name+"/accept_ra", []byte("0"), 0644)
		os.WriteFile("/proc/sys/net/ipv6/conf/"+ifc.Name+"/autoconf", []byte("0"), 0644)
		for _, a := range ifc.Addrs {
			addr, err := netlink.ParseAddr(a)
			if err != nil {
				errs = append(errs, fmt.Sprintf("bad address %s: %v", a, err))
				continue
			}
			if addr.IP.To4() == nil {
				addr.Flags = unix.IFA_F_NODAD
			}
			if err := netlink.AddrReplace(link, addr); err != nil {
				errs = append(errs, fmt.Sprintf("add %s to %s: %v", a, ifc.Name, err))
			}
		}
		if err := netlink.LinkSetUp(link); err != nil {
			errs = append(errs, fmt.Sprintf("up %s: %v", ifc.Name, err))
		}
		if ifc.DHCP {
			if err := runDHCP(ifc.Name); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if cfg.Net.Gateway4 != "" {
		gw := net.ParseIP(cfg.Net.Gateway4)
		r := &netlink.Route{Gw: gw, Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}}
		if err := netlink.RouteReplace(r); err != nil {
			errs = append(errs, fmt.Sprintf("default route via %s: %v", gw, err))
		}
	}
	if cfg.Net.Gateway6 != "" {
		gw := net.ParseIP(cfg.Net.Gateway6)
		r := &netlink.Route{Gw: gw, Dst: &net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}}
		if err := netlink.RouteReplace(r); err != nil {
			errs = append(errs, fmt.Sprintf("default v6 route via %s: %v", gw, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func runDHCP(iface string) error {
	bin := ""
	for _, c := range []string{"/sbin/udhcpc", "/usr/sbin/udhcpc", "/bin/udhcpc"} {
		if fileExists(c) {
			bin = c
			break
		}
	}
	if bin == "" {
		return fmt.Errorf("dhcp requested on %s but udhcpc is not available", iface)
	}
	devnull, _ := os.Open(os.DevNull)
	s := &ExecSpec{Argv: []string{bin, "-i", iface, "-f", "-t", "20", "-T", "3"}, User: "0", Privileged: true,
		Env: []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}}
	_, _, err := spawnHelper(s, devnull, devnull, devnull, false)
	devnull.Close()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if l, err := netlink.LinkByName(iface); err == nil {
			addrs, _ := netlink.AddrList(l, netlink.FAMILY_V4)
			if len(addrs) > 0 {
				ilog("dhcp: %s got %s", iface, addrs[0].IPNet)
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("dhcp on %s: no lease after 60s", iface)
}
