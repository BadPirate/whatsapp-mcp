package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waVnameCert"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type fakeContacts map[types.JID]types.ContactInfo

func (f fakeContacts) GetAllContacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	return f, nil
}

type fakeChecker struct {
	asked []string
	resp  []types.IsOnWhatsAppResponse
	err   error
}

func (f *fakeChecker) IsOnWhatsApp(_ context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error) {
	f.asked = append(f.asked, phones...)
	return f.resp, f.err
}

func newContactTestStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestNormalizePhone(t *testing.T) {
	good := map[string]string{
		"+31612345670":        "+31612345670",
		"31 6 1234-5670":      "+31612345670",
		" +1 (469) 999.1654 ": "+14699991654",
	}
	for in, want := range good {
		if got, err := normalizePhone(in); err != nil || got != want {
			t.Errorf("normalizePhone(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "12345", "0612345670", "+31abc", "1234567890123456", "31612345670@s.whatsapp.net"} {
		if _, err := normalizePhone(in); err == nil {
			t.Errorf("normalizePhone(%q): want an error", in)
		}
	}
}

func TestParseContactTarget(t *testing.T) {
	good := map[string]string{
		"+31612345670":                  "31612345670@s.whatsapp.net",
		"31612345670@s.whatsapp.net":    "31612345670@s.whatsapp.net",
		"31612345670:12@s.whatsapp.net": "31612345670@s.whatsapp.net",
		"123456789@lid":                 "123456789@lid",
	}
	for in, want := range good {
		if got, err := parseContactTarget(in); err != nil || got.String() != want {
			t.Errorf("parseContactTarget(%q) = %v, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "120363@g.us", "x@broadcast", "nonsense"} {
		if _, err := parseContactTarget(in); err == nil {
			t.Errorf("parseContactTarget(%q): want an error", in)
		}
	}
}

func TestCleanContactName(t *testing.T) {
	if got, err := cleanContactName("  Thermo (water heater) "); err != nil || got != "Thermo (water heater)" {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := cleanContactName(""); err != nil || got != "" {
		t.Errorf("an empty name removes the local name: %q, %v", got, err)
	}
	for _, blank := range []string{" ", "   ", "\u00a0", "\u2028", "\u3000"} {
		if _, err := cleanContactName(blank); err == nil {
			t.Errorf("cleanContactName(%q): white space only must be refused, not delete the name", blank)
		}
	}
	for _, bad := range []string{strings.Repeat("a", 101), "a\nb", "a\u202eb", "a\u200bb", "a\u2028b", "a\u2029b", "a\u00a0b", "a\tb"} {
		if _, err := cleanContactName(bad); err == nil {
			t.Errorf("cleanContactName(%q): want an error", bad)
		}
	}
}

func TestLocalNameWinsInList(t *testing.T) {
	store := newContactTestStore(t)
	thermo := types.NewJID("31612345670", types.DefaultUserServer)
	anna := types.NewJID("14699991654", types.DefaultUserServer)
	contacts := fakeContacts{
		thermo: {Found: true, PushName: "Thermo Heating"},
		anna:   {Found: true, FullName: "Anna Smith", PushName: "annie"},
		types.NewJID("120363", types.GroupServer): {FullName: "not a person"},
	}
	list := func(query string, limit, offset int) []ContactView {
		t.Helper()
		got, err := listContacts(context.Background(), contacts, nil, store, query, limit, offset)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	got := list("", 0, 0)
	if len(got) != 2 || got[0].Name != "Anna Smith" || got[1].Name != "Thermo Heating" {
		t.Fatalf("unexpected list: %+v", got)
	}

	if err := store.setLocalContactName(thermo, "Thermo (water heater)"); err != nil {
		t.Fatal(err)
	}
	got = list("water", 0, 0)
	if len(got) != 1 || got[0].JID != thermo.String() || got[0].Name != "Thermo (water heater)" ||
		got[0].LocalName != "Thermo (water heater)" || got[0].PushName != "Thermo Heating" || got[0].PhoneNumber != "31612345670" {
		t.Fatalf("local name not applied: %+v", got)
	}
	if got = list("+31 612", 0, 0); len(got) != 1 {
		t.Errorf("search by number: %+v", got)
	}
	if got = list("", 1, 1); len(got) != 1 || got[0].JID != thermo.String() {
		t.Errorf("paging: %+v", got)
	}
	if got = list("", 5, 9); len(got) != 0 {
		t.Errorf("offset past the end: %+v", got)
	}

	// A local name for a number whatsmeow has not seen still lists.
	stranger := types.NewJID("4915112345678", types.DefaultUserServer)
	if err := store.setLocalContactName(stranger, "Neighbour"); err != nil {
		t.Fatal(err)
	}
	if got = list("neighbour", 0, 0); len(got) != 1 || got[0].JID != stranger.String() {
		t.Errorf("local-only contact: %+v", got)
	}

	// An empty name removes the override and the other names show again.
	if err := store.setLocalContactName(thermo, ""); err != nil {
		t.Fatal(err)
	}
	if got = list("thermo", 0, 0); len(got) != 1 || got[0].LocalName != "" || got[0].Name != "Thermo Heating" {
		t.Errorf("after clearing: %+v", got)
	}
	if _, err := listContacts(context.Background(), contacts, nil, store, "", 10, -1); err == nil {
		t.Error("negative offset: want an error")
	}
}

func TestCheckNumbers(t *testing.T) {
	checker := &fakeChecker{resp: []types.IsOnWhatsAppResponse{
		{Query: "31612345670", IsIn: true, JID: types.NewJID("31612345670", types.DefaultUserServer),
			VerifiedName: &types.VerifiedName{Details: &waVnameCert.VerifiedNameCertificate_Details{VerifiedName: proto.String("Thermo BV")}}},
		{Query: "14699991654", IsIn: false},
	}}
	got, err := checkNumbers(context.Background(), checker, []string{"+31 6 1234 5670", "bogus", "+1 469 999 1654", "+4915100000000"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(checker.asked, ",") != "+31612345670,+14699991654,+4915100000000" {
		t.Errorf("asked WhatsApp for %v", checker.asked)
	}
	if !got[0].IsOnWhatsApp || got[0].JID != "31612345670@s.whatsapp.net" || got[0].VerifiedName != "Thermo BV" {
		t.Errorf("registered number: %+v", got[0])
	}
	if got[1].Error == "" || got[1].IsOnWhatsApp {
		t.Errorf("bogus number: %+v", got[1])
	}
	if got[2].IsOnWhatsApp || got[2].Error != "" {
		t.Errorf("unregistered number: %+v", got[2])
	}
	if got[3].IsOnWhatsApp {
		t.Errorf("number WhatsApp did not answer for: %+v", got[3])
	}

	if _, err := checkNumbers(context.Background(), checker, nil); err == nil {
		t.Error("no numbers: want an error")
	}
	if _, err := checkNumbers(context.Background(), checker, make([]string, maxCheckNumbers+1)); err == nil {
		t.Error("too many numbers: want an error")
	}
	// Only invalid numbers: WhatsApp is not asked.
	checker.asked = nil
	if _, err := checkNumbers(context.Background(), checker, []string{"nope"}); err != nil || len(checker.asked) != 0 {
		t.Errorf("invalid only: %v, asked %v", err, checker.asked)
	}
	failing := &fakeChecker{err: errors.New("offline")}
	if _, err := checkNumbers(context.Background(), failing, []string{"+31612345670"}); err == nil {
		t.Error("WhatsApp failure: want an error")
	}
}

// fakeLIDMap maps LIDs to phone numbers.
type fakeLIDMap map[string]string

func (f fakeLIDMap) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if pn, ok := f[lid.User]; ok {
		return types.NewJID(pn, types.DefaultUserServer), nil
	}
	return types.EmptyJID, nil
}

func TestLocalNameForPhoneShowsOnLIDContact(t *testing.T) {
	store := newContactTestStore(t)
	lid := types.NewJID("555", types.HiddenUserServer)
	contacts := fakeContacts{lid: {Found: true, PushName: "Thermo Heating"}}
	lids := fakeLIDMap{"555": "31612345670"}
	phone := types.NewJID("31612345670", types.DefaultUserServer)
	if err := store.setLocalContactName(phone, "Thermo (water heater)"); err != nil {
		t.Fatal(err)
	}
	got, err := listContacts(context.Background(), contacts, lids, store, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].JID != lid.String() || got[0].Name != "Thermo (water heater)" || got[0].PhoneNumber != "31612345670" {
		t.Fatalf("want one LID contact with the local name, got %+v", got)
	}

	// A name stored under the LID, with the contact known by phone number, lists once too.
	if err := store.setLocalContactName(phone, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.setLocalContactName(lid, "Via LID"); err != nil {
		t.Fatal(err)
	}
	contacts = fakeContacts{phone: {Found: true, PushName: "Thermo"}}
	got, err = listContacts(context.Background(), contacts, lids, store, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("the number is listed twice: %+v", got)
	}
}

func TestListErrorsAreClassified(t *testing.T) {
	store := newContactTestStore(t)
	_, err := listContacts(context.Background(), fakeContacts{}, nil, store, "", 10, -1)
	var bad badRequestError
	if !errors.As(err, &bad) {
		t.Errorf("a bad offset is the caller's: %v", err)
	}
	_, err = listContacts(context.Background(), failingContacts{}, nil, store, "", 10, 0)
	if err == nil || errors.As(err, &bad) {
		t.Errorf("a store failure is internal: %v", err)
	}
	rec := httptest.NewRecorder()
	writeFailure(rec, "listing contacts", errors.New("sqlite: disk I/O error at /secret/path"))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "sqlite") || strings.Contains(rec.Body.String(), "/secret") {
		t.Errorf("internal detail leaked: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	writeFailure(rec, "x", badRequest("offset must be 0 or greater"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "offset") {
		t.Errorf("bad request: %d %s", rec.Code, rec.Body.String())
	}
}

type failingContacts struct{}

func (failingContacts) GetAllContacts(context.Context) (map[types.JID]types.ContactInfo, error) {
	return nil, errors.New("database is locked")
}
