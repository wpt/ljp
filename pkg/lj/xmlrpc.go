package lj

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultXMLRPCURL = "https://www.livejournal.com/interface/xmlrpc"
	// xmlrpcPageSize is getevents' howmany; LJ caps it at 50.
	xmlrpcPageSize = 50
	// maxXMLRPCCalls bounds one index walk (50 posts per call → 500k posts).
	maxXMLRPCCalls = 10000
	// eventTimeLayout is the getevents eventtime / beforedate format.
	eventTimeLayout = "2006-01-02 15:04:05"
)

// ErrNoXMLRPC is returned by WalkPostIndex when the client's XML-RPC endpoint
// is disabled (see Client.SetXMLRPCURL).
var ErrNoXMLRPC = errors.New("lj: XML-RPC index disabled")

// ErrIncompletePostIndex means the XML-RPC response cannot establish a
// complete index. Callers can use the monthly archives in this case.
var ErrIncompletePostIndex = errors.New("lj: incomplete XML-RPC index")

// PostMeta is one post as listed by LiveJournal's XML-RPC getevents.
type PostMeta struct {
	ID int // the number in the post URL (ditemid)
	// Time is the post date as the author set it, in the journal's local time,
	// "2006-01-02 15:04:05". It orders the index; it is not necessarily
	// creation order (posts can be backdated).
	Time       string
	ReplyCount int // count reported by LiveJournal, zero if unknown
	Subject    string

	replyCountKnown bool
}

// NoReplies reports whether the index explicitly reported zero replies.
func (p PostMeta) NoReplies() bool { return p.replyCountKnown && p.ReplyCount == 0 }

// WalkPostIndex lists a journal's public posts newest first by post date.
// The callback can return false to stop before the rest of the index is read.
// An empty first page or an unresolvable timestamp boundary returns
// ErrIncompletePostIndex, so a caller can check the monthly archives.
func WalkPostIndex(ctx context.Context, client *Client, user string, fn func(PostMeta) bool) error {
	if client.xmlrpcURL == "" {
		return ErrNoXMLRPC
	}
	seen := make(map[int]bool)
	before := ""
	var tail []PostMeta
	for call := 0; call < maxXMLRPCCalls; call++ {
		events, err := getEvents(ctx, client, user, before)
		if err != nil {
			return err
		}
		client.log().Debug("xmlrpc index page", "before", before, "events", len(events))
		if len(events) == 0 && len(tail) == 0 {
			if call == 0 {
				return fmt.Errorf("%w: empty first page", ErrIncompletePostIndex)
			}
			return nil
		}

		previous := ""
		if len(tail) > 0 {
			previous = tail[0].Time
		}
		oldest := previous
		if len(events) > 0 {
			slices.SortFunc(events, comparePostDates)
			oldest = events[len(events)-1].Time
			if before != "" && events[0].Time >= before {
				return fmt.Errorf("%w: entries did not respect beforedate %s", ErrIncompletePostIndex, before)
			}
			if len(events) >= xmlrpcPageSize && events[0].Time == oldest {
				return fmt.Errorf("%w: a full page shares timestamp %s", ErrIncompletePostIndex, oldest)
			}
		}

		page := tail
		for _, e := range events {
			if !seen[e.ID] {
				page = append(page, e)
				seen[e.ID] = true
			}
		}
		slices.SortFunc(page, comparePostDates)

		// Hold the oldest second until the next page can pick up entries
		// that did not fit. This also makes early stops respect ID tie order.
		tail = nil
		before = oldest
		if oldest != previous {
			cut := len(page)
			for cut > 0 && page[cut-1].Time == oldest {
				cut--
			}
			tail, page = page[cut:], page[:cut]
			t, _ := time.Parse(eventTimeLayout, oldest) // checked by getEvents
			before = t.Add(time.Second).Format(eventTimeLayout)
		}
		for _, e := range page {
			if !fn(e) {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: index for %s exceeded %d pages", ErrIncompletePostIndex, user, maxXMLRPCCalls)
}

func comparePostDates(a, b PostMeta) int {
	return cmp.Or(strings.Compare(b.Time, a.Time), cmp.Compare(b.ID, a.ID))
}

// fetchXMLRPCIndex returns every post ID via WalkPostIndex, ascending.
func fetchXMLRPCIndex(ctx context.Context, client *Client, user string) ([]int, error) {
	var ids []int
	err := WalkPostIndex(ctx, client, user, func(m PostMeta) bool {
		ids = append(ids, m.ID)
		return true
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(ids)
	return ids, nil
}

// getEvents runs one getevents lastn call.
func getEvents(ctx context.Context, client *Client, user, before string) ([]PostMeta, error) {
	resp, err := client.post(ctx, client.xmlrpcURL, geteventsRequest(user, before))
	if err != nil {
		return nil, fmt.Errorf("xmlrpc getevents: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("xmlrpc getevents: read: %w", err)
	}
	var r xrResponse
	if err := xml.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("xmlrpc getevents: decode: %w", err)
	}
	if r.Fault != nil {
		return nil, fmt.Errorf("xmlrpc getevents: fault %d: %s",
			r.Fault.member("faultCode").int(), r.Fault.member("faultString").str())
	}
	if len(r.Params) == 0 {
		return nil, fmt.Errorf("xmlrpc getevents: empty response")
	}
	evs := r.Params[0].member("events")
	if evs.Array == nil {
		return nil, fmt.Errorf("xmlrpc getevents: no events array")
	}
	out := make([]PostMeta, 0, len(evs.Array.Values))
	for _, ev := range evs.Array.Values {
		id := ev.member("ditemid").int()
		if id == 0 { // older servers: ditemid = itemid*256 + anum
			id = ev.member("itemid").int()*256 + ev.member("anum").int()
		}
		if id <= 0 {
			return nil, fmt.Errorf("%w: event without a post ID", ErrIncompletePostIndex)
		}
		meta := PostMeta{ID: id, Time: ev.member("eventtime").str(), Subject: ev.member("subject").str()}
		when, err := time.Parse(eventTimeLayout, meta.Time)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid event date for post %d", ErrIncompletePostIndex, id)
		}
		meta.Time = when.Format(eventTimeLayout)
		if count, err := strconv.Atoi(strings.TrimSpace(ev.member("reply_count").str())); err == nil && count >= 0 {
			meta.ReplyCount = count
			meta.replyCountKnown = true
		}
		out = append(out, meta)
	}
	return out, nil
}

// geteventsRequest builds an anonymous getevents lastn call: 50 posts before
// `before` (empty = newest), bodies truncated and props omitted since only
// the listing is needed.
func geteventsRequest(user, before string) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0"?><methodCall><methodName>LJ.XMLRPC.getevents</methodName><params><param><value><struct>`)
	member := func(name, typ, val string) {
		fmt.Fprintf(&b, "<member><name>%s</name><value><%s>", name, typ)
		_ = xml.EscapeText(&b, []byte(val))
		fmt.Fprintf(&b, "</%s></value></member>", typ)
	}
	member("usejournal", "string", user)
	member("ver", "int", "1")
	member("selecttype", "string", "lastn")
	member("howmany", "int", strconv.Itoa(xmlrpcPageSize))
	member("truncate", "int", "4")
	member("noprops", "int", "1")
	member("lineendings", "string", "unix")
	if before != "" {
		member("beforedate", "string", before)
	}
	b.WriteString(`</struct></value></param></params></methodCall>`)
	return b.Bytes()
}

// xrResponse and xrValue decode the subset of XML-RPC that getevents uses.
type xrResponse struct {
	Params []xrValue `xml:"params>param>value"`
	Fault  *xrValue  `xml:"fault>value"`
}

type xrValue struct {
	String *string `xml:"string"`
	Int    *string `xml:"int"`
	I4     *string `xml:"i4"`
	Base64 *string `xml:"base64"`
	Struct *struct {
		Members []struct {
			Name  string  `xml:"name"`
			Value xrValue `xml:"value"`
		} `xml:"member"`
	} `xml:"struct"`
	Array *struct {
		Values []xrValue `xml:"data>value"`
	} `xml:"array"`
	Text string `xml:",chardata"` // untyped <value>text</value> is a string
}

func (v xrValue) member(name string) xrValue {
	if v.Struct != nil {
		for _, m := range v.Struct.Members {
			if m.Name == name {
				return m.Value
			}
		}
	}
	return xrValue{}
}

func (v xrValue) str() string {
	switch {
	case v.String != nil:
		return *v.String
	case v.Base64 != nil: // LJ sends non-ASCII strings base64-encoded
		if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(*v.Base64)); err == nil {
			return string(b)
		}
		return ""
	case v.Int != nil:
		return *v.Int
	case v.I4 != nil:
		return *v.I4
	}
	return strings.TrimSpace(v.Text)
}

func (v xrValue) int() int {
	n, _ := strconv.Atoi(strings.TrimSpace(v.str()))
	return n
}
