package main

import (
 "bytes"
 "compress/gzip"
 "context"
 "crypto/sha256"
 "embed"
 "encoding/json"
 "errors"
 "fmt"
 "io"
 "log"
 "net"
	"net/http"
 "net/netip"
 "net/url"
 "os"
 "runtime/debug"
 "strconv"
 "strings"
 "sync"
 "time"
)

const version = "0.4.0"

// Build metadata is injected by build.sh or the Docker build. Never substitute
// process start time or the current request time for the compilation date.
var buildDate string
var buildRevision string

type versionInfo struct {
 Version string `json:"version"`
 BuildDate string `json:"build_date"`
 Revision string `json:"revision"`
}

func currentVersion() versionInfo {
 v:=versionInfo{Version:version,Revision:buildRevision}
 if stamp,e:=time.Parse(time.RFC3339,buildDate);e==nil {v.BuildDate=stamp.UTC().Format(time.RFC3339)}
 if info,ok:=debug.ReadBuildInfo();ok && v.Revision=="" {
  for _,s:=range info.Settings {if s.Key=="vcs.revision" {v.Revision=s.Value;break}}
 }
 if len(v.Revision)>12 {v.Revision=v.Revision[:12]}
 return v
}

//go:embed index.html
var assets embed.FS

type dataset struct {
 Data json.RawMessage
 FetchedAt time.Time
 Error string
}
type report struct {
 Resource string
 Kind string
 GeneratedAt time.Time
 Datasets map[string]dataset
 RPKI []validation
}
type validation struct { ASN string; Prefix string; Status string; Detail string }
type entry struct { value dataset; expires time.Time }
type flight struct { done chan struct{}; value dataset }
const cacheMaxBytes = 32 << 20
const cacheMaxEntries = 256
// RIPEstat can take 15+ seconds to start answering for very large networks on a cold query,
// and some answers (as-routing-consistency for AS13335) exceed 5 MiB uncompressed.
const upstreamMaxBytes = 8 << 20
const upstreamHeaderWait = 25 * time.Second
const upstreamTotalWait = 30 * time.Second
const slowSourceMsg = "RIPEstat did not answer in time; very large networks can take a while, so try again in a minute"

type service struct {
 client *http.Client
 mu sync.Mutex
 cache map[string]entry
 cacheBytes int
 inflight map[string]*flight
 slots chan struct{}
 budget chan struct{}
}
func normalize(s string) (string,string,error) {
 s=strings.TrimSpace(s)
 if len(s)==0 || len(s)>80 { return "","",errors.New("invalid resource") }
 if p,e:=netip.ParsePrefix(s); e==nil && p.Addr().Zone()=="" { return p.Masked().String(),"prefix",nil }
 if a,e:=netip.ParseAddr(s); e==nil && a.Zone()=="" { return a.Unmap().String(),"ip",nil }
 n:=strings.TrimPrefix(strings.ToUpper(s),"AS")
 for _,c:=range n { if c<'0'||c>'9' { return "","",errors.New("expected ASN, IP or CIDR") } }
 v,e:=strconv.ParseUint(n,10,32)
 if e!=nil||v==0||v==4294967295 { return "","",errors.New("invalid ASN") }
 return fmt.Sprintf("AS%d",v),"asn",nil
}
func newService() *service {
 tr:=http.DefaultTransport.(*http.Transport).Clone()
 tr.Proxy=nil
 tr.MaxConnsPerHost=4
 tr.MaxIdleConnsPerHost=4
 tr.MaxIdleConns=8
 tr.ResponseHeaderTimeout=upstreamHeaderWait
 s:=&service{client:&http.Client{Transport:tr,Timeout:upstreamTotalWait,CheckRedirect:func(*http.Request,[]*http.Request)error{return http.ErrUseLastResponse}},cache:make(map[string]entry),inflight:make(map[string]*flight),slots:make(chan struct{},4),budget:make(chan struct{},12)}
 for i:=0;i<12;i++ { s.budget<-struct{}{} }
 go func(){ t:=time.NewTicker(time.Second); defer t.Stop(); for range t.C { select {case s.budget<-struct{}{}:default:} } }()
 return s
}
func (s *service) fetch(ctx context.Context, endpoint, resource, prefix string) dataset {
 q:=url.Values{"resource":{resource},"sourceapp":{"derbent"}}
 if prefix!="" { q.Set("prefix",prefix) }
 if endpoint=="announced-prefixes" { q.Set("starttime",time.Now().UTC().Add(-24*time.Hour).Format("2006-01-02")) }
 u:="https://stat.ripe.net/data/"+endpoint+"/data.json?"+q.Encode()
 return s.cachedFetch(ctx,u)
}

// Coalesce identical upstream requests. Callers cancel independently; shared
// work is bounded in both duration and concurrency.
func (s *service) cachedFetch(ctx context.Context,u string) dataset {
 now:=time.Now().UTC()
 if ctx.Err()!=nil{return dataset{Error:"request timed out",FetchedAt:now}}
 s.mu.Lock()
 if e,ok:=s.cache[u];ok {
  if now.Before(e.expires){s.mu.Unlock();return e.value}
  s.removeCache(u)
 }
 f,exists:=s.inflight[u]
 if !exists {
  if len(s.inflight)>=64{s.mu.Unlock();return dataset{Error:"upstream queue busy; retry later",FetchedAt:now}}
  f=&flight{done:make(chan struct{})}
  s.inflight[u]=f
  go func(){
   shared,cancel:=context.WithTimeout(context.Background(),upstreamTotalWait);defer cancel()
   d:=s.fetchUpstream(shared,u)
   s.mu.Lock()
   if d.Error==""{s.putCache(u,d,time.Now().UTC())}
   f.value=d
   delete(s.inflight,u)
   close(f.done)
   s.mu.Unlock()
  }()
 }
 s.mu.Unlock()
 select {
 case <-f.done:return f.value
 case <-ctx.Done():return dataset{Error:"request timed out",FetchedAt:time.Now().UTC()}
 }
}

// Cache accounting includes retained payload and a conservative entry estimate.
// These helpers require s.mu.
func cacheCost(k string,d dataset)int{return len(k)+len(d.Data)+len(d.Error)+256}
func(s *service) removeCache(k string){if e,ok:=s.cache[k];ok{s.cacheBytes-=cacheCost(k,e.value);delete(s.cache,k)}}
func(s *service) putCache(k string,d dataset,now time.Time){
 cost:=cacheCost(k,d);if cost>cacheMaxBytes{return}
 s.removeCache(k)
 for key,e:=range s.cache{if !now.Before(e.expires){s.removeCache(key)}}
 for len(s.cache)>=cacheMaxEntries||s.cacheBytes+cost>cacheMaxBytes{
  var oldest string;var expires time.Time
  for key,e:=range s.cache{if oldest==""||e.expires.Before(expires){oldest=key;expires=e.expires}}
  if oldest==""{break};s.removeCache(oldest)
 }
 s.cache[k]=entry{d,now.Add(5*time.Minute)};s.cacheBytes+=cost
}
func isTimeout(err error) bool {
 var ne net.Error
 return errors.Is(err,context.DeadlineExceeded)||(errors.As(err,&ne)&&ne.Timeout())
}
func (s *service) fetchUpstream(ctx context.Context,u string) dataset {
 now:=time.Now().UTC()
 fail:=func(msg string)dataset{return dataset{Error:msg,FetchedAt:now}}
 select {case <-s.budget:case <-ctx.Done():return fail("request timed out");default:return fail("upstream rate budget exhausted; retry later")}
 select {case s.slots<-struct{}{}:defer func(){<-s.slots}();case <-ctx.Done():return fail("request timed out")}
 req,err:=http.NewRequestWithContext(ctx,http.MethodGet,u,nil)
 if err!=nil{return fail("request failed")}
 req.Header.Set("User-Agent","Derbent/"+version+" (+https://bgp.akcin.net)")
 resp,err:=s.client.Do(req)
 if err!=nil{if isTimeout(err){return fail(slowSourceMsg)};return fail("source unavailable")}
 defer resp.Body.Close()
 if resp.StatusCode!=200{return fail(fmt.Sprintf("source returned HTTP %d",resp.StatusCode))}
 body,err:=io.ReadAll(io.LimitReader(resp.Body,upstreamMaxBytes+1))
 if err!=nil&&isTimeout(err){return fail(slowSourceMsg)}
 if err!=nil||len(body)>upstreamMaxBytes{return fail("source response too large or incomplete")}
 var envelope struct { Status string; Data json.RawMessage }
 if json.Unmarshal(body,&envelope)!=nil||envelope.Status!="ok"||len(envelope.Data)==0||string(envelope.Data)=="null"{return fail("source returned no usable data")}
 d:=dataset{Data:envelope.Data,FetchedAt:time.Now().UTC()}

 return d
}
func (s *service) diagnose(ctx context.Context,r,k string) report { return s.diagnoseProgress(ctx,r,k,nil) }
func (s *service) diagnoseProgress(ctx context.Context,r,k string,emit func(string,dataset)) report {
 out:=report{Resource:r,Kind:k,GeneratedAt:time.Now().UTC(),Datasets:map[string]dataset{},RPKI:[]validation{}}
 target:=r
 if k=="ip" {
  d:=s.fetch(ctx,"network-info",r,"");out.Datasets["network-info"]=d;if emit!=nil{emit("network-info",d)}
  var n struct{ Prefix string }
  if json.Unmarshal(d.Data,&n)!=nil||n.Prefix=="" {return out}
  p,err:=netip.ParsePrefix(n.Prefix); a,_:=netip.ParseAddr(r)
  if err!=nil||!p.Contains(a){return out}; target=p.Masked().String()
 }
 endpoints:=[]string{"routing-status","prefix-overview"}
 if k=="asn" { endpoints=[]string{"as-overview","routing-status","announced-prefixes","asn-neighbours","as-routing-consistency"} }
 var wg sync.WaitGroup
 var mu sync.Mutex
 for _,ep:=range endpoints { wg.Add(1);go func(ep string){defer wg.Done();d:=s.fetch(ctx,ep,target,"");mu.Lock();out.Datasets[ep]=d;if emit!=nil{emit(ep,d)};mu.Unlock()}(ep) };wg.Wait()
 // Exact origin pairs from routing-status only; never assume an enclosing prefix is announced.
 if k!="asn" {
  var routing struct{ Origins []struct{ Origin json.RawMessage } }
  if json.Unmarshal(out.Datasets["routing-status"].Data,&routing)==nil {
   seen:=map[string]bool{}
   var origins []string
   for _,o:=range routing.Origins {
    a,kind,err:=normalize(strings.Trim(string(o.Origin),"\""))
    if err!=nil||kind!="asn"||seen[a]{continue}
    if len(origins)>=8{break};seen[a]=true;origins=append(origins,a)
   }
   out.RPKI=make([]validation,len(origins))
   for i,a:=range origins{wg.Add(1);go func(i int,a string){defer wg.Done();out.RPKI[i]=s.validate(ctx,a,target)}(i,a)}
   wg.Wait()
  }
 }
 return out
}
func (s *service) validate(ctx context.Context,asn,prefix string) validation {
 d:=s.fetch(ctx,"rpki-validation",asn,prefix)
 var v struct{Status,Description string}
 if d.Error!=""||json.Unmarshal(d.Data,&v)!=nil {return validation{asn,prefix,"unavailable",d.Error}}
 switch v.Status {case "valid","invalid_asn","invalid_length","unknown":default:v.Status="unavailable"}
 return validation{asn,prefix,v.Status,v.Description}
}
func writeJSON(w http.ResponseWriter,status int,data any){
 w.Header().Set("Content-Type","application/json; charset=utf-8");w.WriteHeader(status);_ = json.NewEncoder(w).Encode(data)
}

// Static page is compressed once at startup; weak ETags identify the same
// representation regardless of content encoding. API results remain no-store.
func gzipAccepted(value string) bool {
 explicit,wildcard:=-1.0,-1.0
 for _,part:=range strings.Split(value,","){
  fields:=strings.Split(part,";");name:=strings.ToLower(strings.TrimSpace(fields[0]));q:=1.0
  for _,field:=range fields[1:]{kv:=strings.SplitN(strings.TrimSpace(field),"=",2);if len(kv)==2&&strings.EqualFold(kv[0],"q"){v,e:=strconv.ParseFloat(kv[1],64);if e!=nil||v<0||v>1{q=0}else{q=v}}}
  switch name{case "gzip":explicit=q;case "*":wildcard=q}
 }
 if explicit>=0{return explicit>0};return wildcard>0
}
func staticPage() http.HandlerFunc {
 raw,err:=assets.ReadFile("index.html");if err!=nil{panic(err)}
 var b bytes.Buffer;z,_:=gzip.NewWriterLevel(&b,gzip.BestCompression);_,_=z.Write(raw);_ = z.Close()
 compressed:=b.Bytes();etag:=fmt.Sprintf("W/\"%x\"",sha256.Sum256(raw))
 return func(w http.ResponseWriter,r *http.Request){
  h:=w.Header();h.Set("Content-Type","text/html; charset=utf-8");h.Set("Cache-Control","public, max-age=0, must-revalidate");h.Set("ETag",etag);h.Add("Vary","Accept-Encoding")
  for _,tag:=range strings.Split(r.Header.Get("If-None-Match"),","){tag=strings.TrimSpace(tag);if tag=="*"||strings.TrimPrefix(tag,"W/")==strings.TrimPrefix(etag,"W/"){w.WriteHeader(http.StatusNotModified);return}}
  data:=raw;if gzipAccepted(r.Header.Get("Accept-Encoding")){h.Set("Content-Encoding","gzip");data=compressed}
  h.Set("Content-Length",strconv.Itoa(len(data)));if r.Method!="HEAD"{_,_=w.Write(data)}
 }
}

func (s *service) handler() http.Handler {
 mux:=http.NewServeMux()
 active:=make(chan struct{},8)
 mux.HandleFunc("GET /api/v1/diagnose",func(w http.ResponseWriter,r *http.Request){
  resource,kind,err:=normalize(r.URL.Query().Get("resource"))
  if err!=nil {writeJSON(w,400,map[string]string{"error":err.Error()});return}
  select{case active<-struct{}{}:defer func(){<-active}();default:writeJSON(w,429,map[string]string{"error":"server busy; retry later"});return}
  ctx,cancel:=context.WithTimeout(r.Context(),35*time.Second);defer cancel()
  writeJSON(w,200,s.diagnose(ctx,resource,kind))
 })
 mux.HandleFunc("GET /api/v1/diagnose-stream",func(w http.ResponseWriter,r *http.Request){
  resource,kind,err:=normalize(r.URL.Query().Get("resource"))
  if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
  select{case active<-struct{}{}:defer func(){<-active}();default:writeJSON(w,429,map[string]string{"error":"server busy; retry later"});return}
  flusher,ok:=w.(http.Flusher);if !ok{writeJSON(w,501,map[string]string{"error":"streaming unavailable"});return}
  ctx,cancel:=context.WithTimeout(r.Context(),35*time.Second);defer cancel()
  w.Header().Set("Content-Type","application/x-ndjson; charset=utf-8");w.Header().Set("X-Accel-Buffering","no")
  enc:=json.NewEncoder(w)
  send:=func(v any){if ctx.Err()==nil{if enc.Encode(v)!=nil{cancel();return};flusher.Flush()}}
  send(map[string]any{"type":"start","resource":resource,"kind":kind})
  result:=s.diagnoseProgress(ctx,resource,kind,func(name string,d dataset){send(map[string]any{"type":"dataset","name":name,"dataset":d})})
  send(map[string]any{"type":"done","generatedAt":result.GeneratedAt,"rpki":result.RPKI})
 })
 mux.HandleFunc("GET /api/v1/rpki",func(w http.ResponseWriter,r *http.Request){
  a,k,e:=normalize(r.URL.Query().Get("asn"));p,pk,pe:=normalize(r.URL.Query().Get("prefix"))
  if e!=nil||pe!=nil||k!="asn"||pk!="prefix"{writeJSON(w,400,map[string]string{"error":"ASN and CIDR required"});return}
  select{case active<-struct{}{}:defer func(){<-active}();default:writeJSON(w,429,map[string]string{"error":"server busy"});return}
  writeJSON(w,200,s.validate(r.Context(),a,p))
 })
 mux.HandleFunc("GET /api/v1/paths",func(w http.ResponseWriter,r *http.Request){
  resource,kind,err:=normalize(r.URL.Query().Get("resource"))
  if err!=nil||kind=="asn"{writeJSON(w,400,map[string]string{"error":"IP or CIDR required"});return}
  select{case active<-struct{}{}:defer func(){<-active}();default:writeJSON(w,429,map[string]string{"error":"server busy"});return}
  ctx,cancel:=context.WithTimeout(r.Context(),25*time.Second);defer cancel()
  if kind=="ip" {
   d:=s.fetch(ctx,"network-info",resource,"")
   var n struct{Prefix string}
   if d.Error!=""||json.Unmarshal(d.Data,&n)!=nil {writeJSON(w,200,dataset{Error:"covering prefix unavailable",FetchedAt:time.Now().UTC()});return}
   p,e:=netip.ParsePrefix(n.Prefix);a,_:=netip.ParseAddr(resource)
   if e!=nil||!p.Contains(a){writeJSON(w,200,dataset{Error:"covering prefix unavailable",FetchedAt:time.Now().UTC()});return}
   resource=p.Masked().String()
  }
  p,e:=netip.ParsePrefix(resource)
  if e!=nil||(p.Addr().Is4()&&p.Bits()<16)||(p.Addr().Is6()&&p.Bits()<32){writeJSON(w,400,map[string]string{"error":"path lookup requires IPv4 /16 or longer, or IPv6 /32 or longer"});return}
  writeJSON(w,200,s.fetch(ctx,"bgp-state",resource,""))
 })
 mux.HandleFunc("GET /api/v1/version",func(w http.ResponseWriter,r *http.Request){writeJSON(w,200,currentVersion())})
 mux.HandleFunc("GET /healthz",func(w http.ResponseWriter,r *http.Request){writeJSON(w,200,map[string]string{"status":"ok"})})
 mux.HandleFunc("GET /{$}",staticPage())
 return http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("X-Content-Type-Options","nosniff")
  w.Header().Set("Referrer-Policy","no-referrer")
  w.Header().Set("X-Frame-Options","DENY")
  w.Header().Set("Content-Security-Policy","default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
  w.Header().Set("Cache-Control","no-store")
  mux.ServeHTTP(w,r)
 })
}
func main(){
 addr:=os.Getenv("LISTEN_ADDR");if addr==""{addr="127.0.0.1:8080"}
 srv:=&http.Server{Addr:addr,Handler:newService().handler(),ReadHeaderTimeout:5*time.Second,ReadTimeout:10*time.Second,WriteTimeout:45*time.Second,IdleTimeout:30*time.Second,MaxHeaderBytes:8192}
 log.Printf("Derbent listening on %s",addr);log.Fatal(srv.ListenAndServe())
}
