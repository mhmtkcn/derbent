package main
import (
 "encoding/json"
 "net/http"
 "net/http/httptest"
 "testing"
)
func TestNormalize(t *testing.T) {
 for _,c:=range []struct{input,want,kind string}{
 {"as7195","AS7195","asn"},{"7195","AS7195","asn"},{"1.1.1.1","1.1.1.1","ip"},{"2001:db8::1","2001:db8::1","ip"},{"192.0.2.25/24","192.0.2.0/24","prefix"},{"2001:db8::1/32","2001:db8::/32","prefix"},
 }{ got,k,e:=normalize(c.input);if e!=nil||got!=c.want||k!=c.kind{t.Errorf("%q: %q %q %v",c.input,got,k,e)} }
 for _,v:=range []string{"","AS0","AS4294967295","AS4294967296","https://localhost","1.2.3.4/33","fe80::1%eth0","AS1&prefix=abc"} {if _,_,e:=normalize(v);e==nil{t.Errorf("accepted invalid input %q",v)}}
}
func TestRoutes(t *testing.T){
 h:=newService().handler()
 for _,c:=range []struct{path string;status int}{{"/",200},{"/healthz",200},{"/api/v1/version",200},{"/api/v1/diagnose?resource=bad",400},{"/api/v1/rpki?asn=bad",400},{"/unknown",404},{"/api/v1/paths?resource=AS7195",400},{"/api/v1/paths?resource=0.0.0.0/0",400},{"/api/v1/paths?resource=::/0",400}}{
 r:=httptest.NewRequest(http.MethodGet,c.path,nil);w:=httptest.NewRecorder();h.ServeHTTP(w,r);if w.Code!=c.status{t.Errorf("%s: %d",c.path,w.Code)};if w.Header().Get("X-Content-Type-Options")!="nosniff"{t.Error("missing security header")}
 }
}

func TestVersionMetadata(t *testing.T) {
 oldDate,oldRev:=buildDate,buildRevision
 t.Cleanup(func(){buildDate,buildRevision=oldDate,oldRev})
 buildDate="2026-12-12T23:00:00Z"
 buildRevision="0123456789abcdef"
 w:=httptest.NewRecorder()
 newService().handler().ServeHTTP(w,httptest.NewRequest(http.MethodGet,"/api/v1/version",nil))
 var v versionInfo
 if w.Code!=200||json.Unmarshal(w.Body.Bytes(),&v)!=nil||v.Version!=version||v.BuildDate!="2026-12-12T23:00:00Z"||v.Revision!="0123456789ab"{t.Fatalf("incorrect metadata: %s",w.Body.String())}
 buildDate=""
 if currentVersion().BuildDate!=""{t.Fatal("unstamped build must not invent a date")}
}
