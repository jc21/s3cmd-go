package s3cmd

import (
	"bytes"
	"encoding/xml"
	"io"
	"regexp"
	"strings"
)

// node is a minimal ElementTree like element.
type node struct {
	tag      string
	attrs    []xmlAttr
	text     string
	children []*node
}

type xmlAttr struct{ name, value string }

//nolint:revive // an identifier, the scheme is part of it
const xsiNS = "http://www.w3.org/2001/XMLSchema-instance"

// Only the namespace of the top level element is removed, as upstream does.
var reXMLNamespace = regexp.MustCompile(`\A(<?[^>]+?>\s*|\s*)(<\w+) xmlns=['"](https?://[^'"]+)['"]`)

func qname(n xml.Name) string {
	if n.Space == "" {
		return n.Local
	}
	return "{" + n.Space + "}" + n.Local
}

func charsetReader(label string, in io.Reader) (io.Reader, error) {
	e, err := lookupCharset(label)
	if err != nil || e == nil {
		return in, err
	}
	return e.NewDecoder().Reader(in), nil
}

func parseXML(data []byte) (*node, error) {
	data = reXMLNamespace.ReplaceAll(data, []byte("$1$2"))
	d := xml.NewDecoder(bytes.NewReader(data)) //nolint:gosec // only builds a generic tree
	d.CharsetReader = charsetReader
	var root *node
	var stack []*node
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &node{tag: qname(t.Name)}
			for _, a := range t.Attr {
				n.attrs = append(n.attrs, xmlAttr{qname(a.Name), a.Value})
			}
			if len(stack) > 0 {
				p := stack[len(stack)-1]
				p.children = append(p.children, n)
			} else if root == nil {
				root = n
			}
			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			// ElementTree's .text: only what precedes the first child
			if len(stack) > 0 && len(stack[len(stack)-1].children) == 0 {
				stack[len(stack)-1].text += string(t)
			}
		}
	}
	if root == nil {
		return nil, valueErr("no element found")
	}
	return root, nil
}

func getTreeFromXML(data []byte) (*node, error) {
	n, err := parseXML(data)
	if err != nil {
		errorf("Error parsing xml: %s", err)
		errorf("%s", bytesRepr(reXMLNamespace.ReplaceAll(data, []byte("$1$2"))))
	}
	return n, err
}

func (n *node) descendants(tag string, out []*node) []*node {
	for _, c := range n.children {
		if c.tag == tag {
			out = append(out, c)
		}
		out = c.descendants(tag, out)
	}
	return out
}

// find supports the XPath subset in use: "Tag" and ".//A//B".
func (n *node) find(path string) *node {
	if !strings.HasPrefix(path, ".//") {
		for _, c := range n.children {
			if c.tag == path {
				return c
			}
		}
		return nil
	}
	cur := []*node{n}
	for part := range strings.SplitSeq(path[3:], "//") {
		var next []*node
		for _, c := range cur {
			next = c.descendants(part, next)
		}
		cur = next
	}
	if len(cur) == 0 {
		return nil
	}
	return cur[0]
}

func (n *node) findText(path string) (string, bool) {
	if f := n.find(path); f != nil {
		return f.text, true
	}
	return "", false
}

func (n *node) textOf(path string) string { s, _ := n.findText(path); return s }

func (n *node) attr(name string) string {
	for _, a := range n.attrs {
		if a.name == name {
			return a.value
		}
	}
	return ""
}

func (n *node) add(tag, text string) *node {
	c := &node{tag: tag, text: text}
	n.children = append(n.children, c)
	return c
}

// getTextFromXML returns the text at path. An empty path match on the root
// element itself is supported for simple documents like LocationConstraint.
func getTextFromXML(data []byte, path string) (string, error) {
	tree, err := getTreeFromXML(data)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(tree.tag, path) {
		return tree.text, nil
	}
	return tree.textOf(path), nil
}

// xmlText is getTextFromXML for callers that treat errors as "no value".
func xmlText(data []byte, path string) string {
	s, _ := getTextFromXML(data, path)
	return s
}

func rootTagName(data []byte) (string, error) {
	tree, err := getTreeFromXML(data)
	if err != nil {
		return "", err
	}
	return tree.tag, nil
}

// getListFromXML returns the leaf values of every descendant named tag.
func getListFromXML(data []byte, tag string) ([]map[string]string, error) {
	tree, err := getTreeFromXML(data)
	if err != nil {
		return nil, err
	}
	var list []map[string]string
	for _, n := range tree.descendants(tag, nil) {
		item := map[string]string{}
		for _, c := range n.children {
			if len(c.children) == 0 {
				item[c.tag] = n.textOf(".//" + c.tag)
			}
		}
		if len(n.children) > 0 {
			list = append(list, item)
		}
	}
	return list, nil
}

var (
	xmlTextEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	xmlAttrEsc = strings.NewReplacer(
		"&",
		"&amp;",
		"<",
		"&lt;",
		">",
		"&gt;",
		`"`,
		"&quot;",
		"\r",
		"&#13;",
		"\n",
		"&#10;",
		"\t",
		"&#09;",
	)
	domEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
)

// String serialises like ElementTree.tostring().
func (n *node) String() string {
	var b strings.Builder
	n.write(&b)
	return b.String()
}

func (n *node) write(b *strings.Builder) {
	b.WriteString("<" + n.tag)
	for _, a := range n.attrs {
		b.WriteString(" " + a.name + `="` + xmlAttrEsc.Replace(a.value) + `"`)
	}
	if n.text == "" && len(n.children) == 0 {
		b.WriteString(" />")
		return
	}
	b.WriteString(">" + xmlTextEsc.Replace(n.text))
	for _, c := range n.children {
		c.write(b)
	}
	b.WriteString("</" + n.tag + ">")
}

// prettyXML reproduces minidom's toprettyxml(), warts included.
func prettyXML(data []byte) (string, error) {
	type item struct {
		text     string // text node or comment markup when name is empty
		isText   bool
		name     string
		attrs    string
		children []*item
	}
	raw := func(n xml.Name) string {
		if n.Space != "" {
			return n.Space + ":" + n.Local
		}
		return n.Local
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.CharsetReader = charsetReader
	doc := &item{}
	stack := []*item{doc}
	for {
		tok, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		top := stack[len(stack)-1]
		switch t := tok.(type) {
		case xml.StartElement:
			it := &item{name: raw(t.Name)}
			for _, a := range t.Attr {
				it.attrs += " " + raw(a.Name) + `="` + domEsc.Replace(a.Value) + `"`
			}
			top.children = append(top.children, it)
			stack = append(stack, it)
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if top != doc {
				top.children = append(top.children, &item{isText: true, text: domEsc.Replace(string(t))})
			}
		case xml.Comment:
			top.children = append(top.children, &item{text: "<!--" + string(t) + "-->"})
		}
	}
	if len(doc.children) == 0 {
		return "", valueErr("no element found")
	}
	var b strings.Builder
	var write func(it *item, indent string)
	write = func(it *item, indent string) {
		if it.name == "" {
			b.WriteString(indent + it.text + "\n")
			return
		}
		b.WriteString(indent + "<" + it.name + it.attrs)
		switch {
		case len(it.children) == 0:
			b.WriteString("/>\n")
			return
		case len(it.children) == 1 && it.children[0].isText:
			b.WriteString(">" + it.children[0].text)
		default:
			b.WriteString(">\n")
			for _, c := range it.children {
				write(c, indent+"\t")
			}
			b.WriteString(indent)
		}
		b.WriteString("</" + it.name + ">\n")
	}
	b.WriteString("<?xml version=\"1.0\" ?>\n")
	for _, c := range doc.children {
		write(c, "")
	}
	return b.String(), nil
}
