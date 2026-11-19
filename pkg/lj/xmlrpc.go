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

// PostMeta is one post as listed by LiveJournal's XML-RPC getevents.
type PostMeta struct {
	ID int // the number in the post URL (ditemid)
	// Time is the post date as the author set it, in the journal's local time,
	// "2006-01-02 15:04:05". It orders the index; it is not necessarily
	// creation order (posts can be backdated).
	Time       string
	ReplyCount int // exact count of visible comments
	Subject    string
}

// WalkPostIndex lists a journal's public posts newest → oldest by post date,
// calling fn once per post; fn returns false to stop early. It uses
// LiveJournal's XML-RPC getevents, which needs no login for public entries and
// returns 50 posts per call with exact reply counts — a whole journal costs
// ceil(posts/50) small requests instead of hundreds of archive pages. Event
// bodies are requested truncated; fetch posts with ParsePost.
//
// Returns ErrNoXMLRPC when the client has no XML-RPC endpoint, and an error
// for an XML-RPC fault (e.g. unknown journal).
func WalkPostIndex(ctx context.Context, client *Client, user string, fn func(PostMeta) bool) error {
	if client.xmlrpcURL == "" {
		return ErrNoXMLRPC
	}
	log := client.log()
	seen := make(map[int]bool)
	// Pages are cut with beforedate = oldest date seen + 1s, so posts sharing
	// that second are asked for again (dedup'd via seen) instead of being
	// skipped by an exclusive bound. Only when a page brings nothing new is the
	// bound tightened to the exact oldest date, and a second empty page ends
	// the walk. A short page is not trusted as the end: LJ may drop entries it
	// won't show anonymously after applying the page size.
	var oldest time.Time
	exclusive := false
	for call := 0; call < maxXMLRPCCalls; call++ {
		before := ""
		switch {
		case oldest.IsZero():
		case exclusive:
			before = oldest.Format(eventTimeLayout)
		default:
			before = oldest.Add(time.Second).Format(eventTimeLayout)
		}
		events, err := getEvents(ctx, client, user, before)
		if err != nil {
			return err
		}
		log.Debug("xmlrpc index page", "before", before, "events", len(events))
		slices.SortFunc(events, func(a, b PostMeta) int {
			return cmp.Or(strings.Compare(b.Time, a.Time), b.ID-a.ID)
		})
		added := 0
		for _, e := range events {
			if t, err := time.Parse(eventTimeLayout, e.Time); err == nil && (oldest.IsZero() || t.Before(oldest)) {
				oldest = t
			}
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			added++
			if !fn(e) {
				return nil
			}
		}
		if added == 0 {
			if exclusive || oldest.IsZero() {
				return nil
			}
			exclusive = true
			continue
		}
		exclusive = false
	}
	return fmt.Errorf("xmlrpc index for %s: more than %d pages", user, maxXMLRPCCalls)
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
			continue
		}
		out = append(out, PostMeta{
			ID:         id,
			Time:       ev.member("eventtime").str(),
			ReplyCount: ev.member("reply_count").int(),
			Subject:    ev.member("subject").str(),
		})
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
