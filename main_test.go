package main
import (
 "bytes"
 "compress/gzip"
 "context"
 "encoding/json"
 "fmt"
 "io"
 "strings"
 "sync"
 "sync/atomic"
 "time"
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

type mockTransport func(*http.Request)(*http.Response,error)
func(m mockTransport)RoundTrip(r *http.Request)(*http.Response,error){return m(r)}
func mockResponse(body string)*http.Response{return &http.Response{StatusCode:200,Body:io.NopCloser(strings.NewReader(body)),Header:make(http.Header)}}

func TestStaticCompressionAndETag(t *testing.T){
 h:=newService().handler()
 r:=httptest.NewRequest("GET","/",nil);r.Header.Set("Accept-Encoding","gzip")
 w:=httptest.NewRecorder();h.ServeHTTP(w,r)
 if w.Code!=200||w.Header().Get("Content-Encoding")!="gzip"||w.Header().Get("ETag")==""{t.Fatal(w.Code,w.Header())}
 compressedSize:=w.Body.Len();z,e:=gzip.NewReader(w.Body);if e!=nil{t.Fatal(e)};defer z.Close()
 raw,e:=io.ReadAll(z);if e!=nil{t.Fatal(e)};expected,_:=assets.ReadFile("index.html")
 if !bytes.Equal(raw,expected){t.Fatal("decompressed asset differs")}
 t.Logf("HTML: %d bytes uncompressed, %d bytes gzip",len(raw),compressedSize)
 r=httptest.NewRequest("GET","/",nil);r.Header.Set("If-None-Match",w.Header().Get("ETag"))
 v:=httptest.NewRecorder();h.ServeHTTP(v,r)
 if v.Code!=304||v.Body.Len()!=0{t.Fatal("conditional request failed")}
 r=httptest.NewRequest("GET","/",nil);r.Header.Set("Accept-Encoding","gzip;q=0,*;q=1")
 v=httptest.NewRecorder();h.ServeHTTP(v,r)
 if v.Header().Get("Content-Encoding")!=""||!bytes.Equal(v.Body.Bytes(),expected){t.Fatal("gzip explicitly forbidden")}
}
func TestSharedUpstreamRequests(t *testing.T){
 s:=newService();var calls atomic.Int32
 release:=make(chan struct{})
 s.client.Transport=mockTransport(func(r *http.Request)(*http.Response,error){
  calls.Add(1);select{case <-release:case <-r.Context().Done():return nil,r.Context().Err()}
  return mockResponse("{\"status\":\"ok\",\"data\":{\"holder\":\"Test\"}}"),nil
 })
 var wg sync.WaitGroup
 for i:=0;i<20;i++{wg.Add(1);go func(){defer wg.Done();d:=s.fetch(context.Background(),"as-overview","AS7195","");if d.Error!=""{t.Error(d.Error)}}()}
 close(release);wg.Wait()
 if calls.Load()!=1{t.Fatalf("expected 1 upstream call, got %d",calls.Load())}
 d:=s.fetch(context.Background(),"as-overview","AS7195","");if d.Error!=""||calls.Load()!=1{t.Fatal("cache miss")}
}
func TestCacheByteBudget(t *testing.T){
 s:=newService();payload:=make([]byte,2<<20)
 s.mu.Lock();defer s.mu.Unlock()
 for i:=0;i<40;i++{s.putCache(fmt.Sprint(i),dataset{Data:payload},time.Now())}
 if s.cacheBytes>cacheMaxBytes||len(s.cache)>=40{t.Fatal("cache budget not enforced")}
 var cost int;for k,v:=range s.cache{cost+=cacheCost(k,v.value)}
 if cost!=s.cacheBytes{t.Fatal("cache accounting mismatch")}
}
func TestDiagnosticStream(t *testing.T){
 s:=newService();s.client.Transport=mockTransport(func(r *http.Request)(*http.Response,error){return mockResponse("{\"status\":\"ok\",\"data\":{}}"),nil})
 w:=httptest.NewRecorder();s.handler().ServeHTTP(w,httptest.NewRequest("GET","/api/v1/diagnose-stream?resource=AS7195",nil))
 if w.Code!=200||!w.Flushed||w.Header().Get("Cache-Control")!="no-store"{t.Fatal(w.Code,w.Header())}
 lines:=strings.Split(strings.TrimSpace(w.Body.String()),"\n")
 if len(lines)!=7{t.Fatalf("expected start, 5 datasets and done; got %d",len(lines))}
 for i,line:=range lines{var event struct{Type string};if json.Unmarshal([]byte(line),&event)!=nil{t.Fatal(line)};want:="dataset";if i==0{want="start"};if i==len(lines)-1{want="done"};if event.Type!=want{t.Fatalf("event %d: %s",i,event.Type)}}
}
func BenchmarkStaticPageGzip(b *testing.B){
 h:=staticPage();r:=httptest.NewRequest("GET","/",nil);r.Header.Set("Accept-Encoding","gzip");b.ReportAllocs();b.ResetTimer()
 for i:=0;i<b.N;i++{h.ServeHTTP(httptest.NewRecorder(),r)}
}
func BenchmarkCachedLookup(b *testing.B){
 s:=newService();s.client.Transport=mockTransport(func(r *http.Request)(*http.Response,error){return mockResponse("{\"status\":\"ok\",\"data\":{}}"),nil});s.fetch(context.Background(),"as-overview","AS7195","")
 b.ReportAllocs();b.ResetTimer();for i:=0;i<b.N;i++{s.fetch(context.Background(),"as-overview","AS7195","")}
}

func TestSlowSourceMessage(t *testing.T){
 s:=newService();s.client.Transport=mockTransport(func(r *http.Request)(*http.Response,error){return nil,context.DeadlineExceeded})
 d:=s.fetch(context.Background(),"routing-status","AS13335","")
 if d.Error!=slowSourceMsg{t.Fatalf("got %q",d.Error)}
}
func TestLargeSourcePayload(t *testing.T){
 big:="{\"status\":\"ok\",\"data\":{\"x\":\""+strings.Repeat("a",5<<20)+"\"}}"
 s:=newService();s.client.Transport=mockTransport(func(r *http.Request)(*http.Response,error){return mockResponse(big),nil})
 if d:=s.fetch(context.Background(),"as-routing-consistency","AS13335","");d.Error!=""{t.Fatalf("5 MiB payload rejected: %s",d.Error)}
 huge:="{\"status\":\"ok\",\"data\":{\"x\":\""+strings.Repeat("a",9<<20)+"\"}}"
 s2:=newService();s2.client.Transport=mockTransport(func(r *http.Request)(*http.Response,error){return mockResponse(huge),nil})
 if d:=s2.fetch(context.Background(),"as-routing-consistency","AS13335","");d.Error==""{t.Fatal("9 MiB payload accepted")}
}
