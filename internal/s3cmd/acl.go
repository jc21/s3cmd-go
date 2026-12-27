package s3cmd

import (
	"slices"
	"strings"
)

// These are identifiers, nothing is ever fetched from there.
//
//nolint:revive // the scheme is part of the identifier
const (
	allUsersURI    = "http://acs.amazonaws.com/groups/global/AllUsers"
	logDeliveryURI = "http://acs.amazonaws.com/groups/s3/LogDelivery"
	s3XMLNS        = "http://s3.amazonaws.com/doc/2006-03-01/"
	loggingXMLNS   = "http://doc.s3.amazonaws.com/2006-03-01"
	groupURIPrefix = "http://acs.amazonaws.com/groups/"
)

type grantee struct{ xsiType, tag, name, displayName, permission string }

func (g *grantee) isAllUsers() bool { return g.tag == "URI" && g.name == allUsersURI }
func (g *grantee) isAnonRead() bool {
	return g.isAllUsers() && in(g.permission, "READ", permFullControl)
}
func (g *grantee) isAnonWrite() bool {
	return g.isAllUsers() && in(g.permission, "WRITE", permFullControl)
}
func (g *grantee) matches(name string) bool {
	return strings.ToLower(g.name) == name || g.displayName != "" && strings.ToLower(g.displayName) == name
}

func (g *grantee) element() *node {
	el := &node{tag: "Grant"}
	gr := el.add("Grantee", "")
	gr.attrs = []xmlAttr{{"xmlns:xsi", xsiNS}, {"xsi:type", g.xsiType}}
	gr.add(g.tag, g.name)
	el.add("Permission", g.permission)
	return el
}

func anonReadGrantee() *grantee {
	return &grantee{xsiType: typeGroup, tag: "URI", name: allUsersURI, permission: "READ"}
}

type acl struct {
	ownerID, ownerNick string
	grantees           []*grantee
}

func parseACL(data []byte) (*acl, error) {
	a := &acl{}
	if len(data) == 0 {
		return a, nil
	}
	tree, err := getTreeFromXML(data)
	if err != nil {
		return nil, err
	}
	a.ownerID = tree.textOf(".//Owner//ID")
	a.ownerNick = tree.textOf(".//Owner//DisplayName")
	for _, n := range tree.descendants("Grant", nil) {
		g := n.find(".//Grantee")
		if g == nil {
			return nil, valueErr("ACL grant without grantee")
		}
		gr := &grantee{xsiType: g.attr("{" + xsiNS + "}type"), permission: n.textOf("Permission")}
		for _, c := range g.children {
			if c.tag == "DisplayName" {
				gr.displayName = c.text
			} else {
				gr.tag, gr.name = c.tag, c.text
			}
		}
		a.grantees = append(a.grantees, gr)
	}
	return a, nil
}

// grantList returns {grantee, permission} pairs for display.
func (a *acl) grantList() [][2]string {
	l := make([][2]string, 0, len(a.grantees))
	for _, g := range a.grantees {
		name := g.name
		if g.displayName != "" {
			name = g.displayName
		} else if g.isAllUsers() {
			name = "*anon*"
		}
		l = append(l, [2]string{name, g.permission})
	}
	return l
}

func (a *acl) any(f func(*grantee) bool) bool {
	return slices.ContainsFunc(a.grantees, f)
}

func (a *acl) remove(f func(*grantee) bool) {
	var keep []*grantee
	for _, g := range a.grantees {
		if !f(g) {
			keep = append(keep, g)
		}
	}
	a.grantees = keep
}

func (a *acl) isAnonRead() bool  { return a.any((*grantee).isAnonRead) }
func (a *acl) isAnonWrite() bool { return a.any((*grantee).isAnonWrite) }

func (a *acl) grantAnonRead() {
	if !a.isAnonRead() {
		a.grantees = append(a.grantees, anonReadGrantee())
	}
}

func (a *acl) grant(name, permission string) {
	permission = strings.ToUpper(permission)
	lname := strings.ToLower(name)
	if a.any(func(g *grantee) bool {
		return strings.ToLower(g.name) == lname &&
			(g.permission == permFullControl || strings.ToUpper(g.permission) == permission)
	}) {
		return
	}
	if permission == "ALL" {
		permission = permFullControl
	}
	if permission == permFullControl {
		a.revoke(name, "ALL")
	}
	g := &grantee{name: lname, permission: permission}
	switch {
	case strings.Contains(name, "@"):
		g.xsiType, g.tag = "AmazonCustomerByEmail", "EmailAddress"
	case strings.Contains(name, groupURIPrefix):
		g.name, g.xsiType, g.tag = name, typeGroup, "URI"
	default:
		g.xsiType, g.tag = "CanonicalUser", "ID"
	}
	a.grantees = append(a.grantees, g)
}

func (a *acl) revoke(name, permission string) {
	name, permission = strings.ToLower(name), strings.ToUpper(permission)
	a.remove(func(g *grantee) bool {
		return g.matches(name) && (permission == "ALL" || strings.ToUpper(g.permission) == permission)
	})
}

func (a *acl) String() string {
	t := &node{tag: "AccessControlPolicy", attrs: []xmlAttr{{attrXMLNS, s3XMLNS}}}
	t.add("Owner", "").add("ID", a.ownerID)
	l := t.add("AccessControlList", "")
	for _, g := range a.grantees {
		l.children = append(l.children, g.element())
	}
	return t.String()
}

// accessLog is the logging configuration of a bucket.
type accessLog struct {
	target *s3URI // nil when logging is disabled
	public bool
}

func parseAccessLog(data []byte) (*accessLog, error) {
	if len(data) == 0 {
		return &accessLog{}, nil
	}
	tree, err := getTreeFromXML(data)
	if err != nil {
		return nil, err
	}
	le := tree.find(".//LoggingEnabled")
	if le == nil {
		return &accessLog{}, nil
	}
	return &accessLog{
		target: &s3URI{kind: kindS3, bucket: le.textOf(".//TargetBucket"), object: le.textOf(".//TargetPrefix")},
	}, nil
}

func (l *accessLog) String() string {
	t := &node{tag: "BucketLoggingStatus", attrs: []xmlAttr{{attrXMLNS, loggingXMLNS}}}
	if l.target != nil {
		le := t.add("LoggingEnabled", "")
		le.add("TargetBucket", l.target.bucket)
		le.add("TargetPrefix", l.target.object)
		if l.public {
			tg := le.add("TargetGrants", "")
			tg.children = append(tg.children, anonReadGrantee().element())
		}
	}
	return t.String()
}
