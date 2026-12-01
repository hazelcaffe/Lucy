package main

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
)

type dnsHandler struct {
	records  map[string][]net.IP
	ptr      map[string]string
	upstream []string
	search   []string
}

// lookup finds a service record. "<service>.<search-domain>" also matches,
// so a wildcard record in an inherited search domain can never shadow a
// service name (e.g. an AAAA query for an IPv4-only service falling through
// to the search list).
func (h *dnsHandler) lookup(name string) ([]net.IP, bool) {
	if ips, ok := h.records[name]; ok {
		return ips, true
	}
	for _, sd := range h.search {
		if strings.HasSuffix(name, "."+sd) {
			if ips, ok := h.records[strings.TrimSuffix(name, "."+sd)]; ok {
				return ips, true
			}
		}
	}
	return nil, false
}

func startDNS(cfg *RunConfig) error {
	listen := cfg.DNS.Listen
	if listen == "" {
		listen = "127.0.0.11"
	}
	h := &dnsHandler{records: map[string][]net.IP{}, ptr: map[string]string{}}
	for _, sd := range cfg.DNS.Search {
		if sd = strings.ToLower(strings.Trim(sd, ".")); sd != "" {
			h.search = append(h.search, sd)
		}
	}
	for name, ips := range cfg.DNS.Records {
		n := strings.ToLower(strings.TrimSuffix(name, "."))
		for _, s := range ips {
			if ip := net.ParseIP(s); ip != nil {
				h.records[n] = append(h.records[n], ip)
				if rev, err := dns.ReverseAddr(s); err == nil {
					if _, ok := h.ptr[rev]; !ok || !strings.Contains(n, ".") {
						h.ptr[rev] = n + "."
					}
				}
			}
		}
	}
	for _, u := range cfg.DNS.Upstream {
		if _, _, err := net.SplitHostPort(u); err != nil {
			u = net.JoinHostPort(u, "53")
		}
		h.upstream = append(h.upstream, u)
	}
	ip := net.ParseIP(listen)

	// Preferred: listen on an ephemeral port and redirect :53 to it with
	// nftables in this netns (exactly what dockerd does), so that services
	// binding 0.0.0.0:53 themselves never collide with us.
	if pc, err := net.ListenPacket("udp4", listen+":0"); err == nil {
		port := pc.LocalAddr().(*net.UDPAddr).Port
		ln, err := net.Listen("tcp4", net.JoinHostPort(listen, strconv.Itoa(port)))
		if err == nil {
			if err := installDNSRedirect(ip, uint16(port)); err == nil {
				serveDNS(pc, ln, h)
				ilog("embedded dns on %s:53 (-> :%d)", listen, port)
				return nil
			} else {
				ilog("nftables redirect unavailable (%v), binding :53 directly", err)
			}
			ln.Close()
		}
		pc.Close()
	}
	pc, err := net.ListenPacket("udp4", listen+":53")
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", listen+":53")
	if err != nil {
		pc.Close()
		return err
	}
	serveDNS(pc, ln, h)
	ilog("embedded dns on %s:53", listen)
	return nil
}

func serveDNS(pc net.PacketConn, ln net.Listener, h *dnsHandler) {
	us := &dns.Server{PacketConn: pc, Handler: h}
	ts := &dns.Server{Listener: ln, Handler: h}
	go us.ActivateAndServe()
	go ts.ActivateAndServe()
}

func (h *dnsHandler) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	if len(r.Question) == 1 {
		q := r.Question[0]
		name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
		if ips, ok := h.lookup(name); ok && q.Qclass == dns.ClassINET {
			m := new(dns.Msg)
			m.SetReply(r)
			m.Authoritative = true
			m.RecursionAvailable = true
			for _, ip := range ips {
				if v4 := ip.To4(); v4 != nil && (q.Qtype == dns.TypeA || q.Qtype == dns.TypeANY) {
					m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 600}, A: v4})
				} else if ip.To4() == nil && (q.Qtype == dns.TypeAAAA || q.Qtype == dns.TypeANY) {
					m.Answer = append(m.Answer, &dns.AAAA{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 600}, AAAA: ip})
				}
			}
			w.WriteMsg(m)
			return
		}
		if q.Qtype == dns.TypePTR {
			if target, ok := h.ptr[strings.ToLower(q.Name)]; ok {
				m := new(dns.Msg)
				m.SetReply(r)
				m.Authoritative = true
				m.RecursionAvailable = true
				m.Answer = append(m.Answer, &dns.PTR{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 600}, Ptr: target})
				w.WriteMsg(m)
				return
			}
		}
	}
	h.forward(w, r)
}

func (h *dnsHandler) forward(w dns.ResponseWriter, r *dns.Msg) {
	proto := "udp"
	if _, ok := w.LocalAddr().(*net.TCPAddr); ok {
		proto = "tcp"
	}
	for _, up := range h.upstream {
		c := &dns.Client{Net: proto, Timeout: 4 * time.Second}
		resp, _, err := c.Exchange(r, up)
		if err == nil && resp != nil && resp.Truncated && proto == "udp" {
			// let the client retry over TCP itself
			w.WriteMsg(resp)
			return
		}
		if err == nil && resp != nil {
			resp.Id = r.Id
			w.WriteMsg(resp)
			return
		}
	}
	m := new(dns.Msg)
	m.SetRcode(r, dns.RcodeServerFailure)
	w.WriteMsg(m)
}

func installDNSRedirect(ip net.IP, port uint16) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t := &nftables.Table{Family: nftables.TableFamilyIPv4, Name: "lucy_dns"}
	c.AddTable(t)
	c.DelTable(t)
	if err := c.Flush(); err != nil {
		// table did not exist; ignore
		c, _ = nftables.New()
	}
	c.AddTable(t)
	out := c.AddChain(&nftables.Chain{Name: "output", Table: t, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityNATDest})
	post := c.AddChain(&nftables.Chain{Name: "postrouting", Table: t, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource})
	ip4 := ip.To4()
	for _, proto := range []byte{unix.IPPROTO_UDP, unix.IPPROTO_TCP} {
		c.AddRule(&nftables.Rule{Table: t, Chain: out, Exprs: []expr.Any{
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(53)},
			&expr.Immediate{Register: 1, Data: ip4},
			&expr.Immediate{Register: 2, Data: binaryutil.BigEndian.PutUint16(port)},
			&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
		}})
		c.AddRule(&nftables.Rule{Table: t, Chain: post, Exprs: []expr.Any{
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
			&expr.Immediate{Register: 1, Data: ip4},
			&expr.Immediate{Register: 2, Data: binaryutil.BigEndian.PutUint16(53)},
			&expr.NAT{Type: expr.NATTypeSourceNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
		}})
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("nft: %v", err)
	}
	return nil
}
