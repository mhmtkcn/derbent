package main

import (
 "context"
 "embed"
 "encoding/json"
 "errors"
 "fmt"
 "io"
 "log"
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

const version = "0.3.1"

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
type service struct {
 client *http.Client
 mu sync.Mutex
 cache map[string]entry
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
 tr.ResponseHeaderTimeout=8*time.Second
 s:=&service{client:&http.Client{Transport:tr,Timeout:12*time.Second,CheckRedirect:func(*http.Request,[]*http.Request)error{return http.ErrUseLastResponse}},cache:make(map[string]entry),slots:make(chan struct{},4),budget:make(chan struct{},12)}
 for i:=0;i<12;i++ { s.budget<-struct{}{} }
 go func(){ t:=time.NewTicker(time.Second); defer t.Stop(); for range t.C { select {case s.budget<-struct{}{}:default:} } }()
 return s
}
func (s *service) fetch(ctx context.Context, endpoint, resource, prefix string) dataset {
 q:=url.Values{"resource":{resource},"sourceapp":{"derbent"}}
 if prefix!="" { q.Set("prefix",prefix) }
 if endpoint=="announced-prefixes" { q.Set("starttime",time.Now().UTC().Add(-24*time.Hour).Format("2006-01-02")) }
 u:="https://stat.ripe.net/data/"+endpoint+"/data.json?"+q.Encode()
 now:=time.Now().UTC()
 s.mu.Lock(); e,ok:=s.cache[u]; s.mu.Unlock()
 if ok && now.Before(e.expires) { return e.value }
 fail:=func(msg string)dataset{return dataset{Error:msg,FetchedAt:now}}
 select {case <-s.budget:case <-ctx.Done():return fail("request timed out");default:return fail("upstream rate budget exhausted; retry later")}
 select {case s.slots<-struct{}{}:defer func(){<-s.slots}();case <-ctx.Done():return fail("request timed out")}
 req,err:=http.NewRequestWithContext(ctx,http.MethodGet,u,nil)
 if err!=nil{return fail("request failed")}
 req.Header.Set("User-Agent","Derbent/"+version+" (+https://bgp.akcin.net)")
 resp,err:=s.client.Do(req)
 if err!=nil{return fail("source unavailable")}
 defer resp.Body.Close()
 if resp.StatusCode!=200{return fail(fmt.Sprintf("source returned HTTP %d",resp.StatusCode))}
 body,err:=io.ReadAll(io.LimitReader(resp.Body,(2<<20)+1))
 if err!=nil||len(body)>2<<20{return fail("source response too large or incomplete")}
 var envelope struct { Status string; Data json.RawMessage }
 if json.Unmarshal(body,&envelope)!=nil||envelope.Status!="ok"||len(envelope.Data)==0||string(envelope.Data)=="null"{return fail("source returned no usable data")}
 d:=dataset{Data:envelope.Data,FetchedAt:time.Now().UTC()}
 s.mu.Lock()
 if len(s.cache)>=256 { for k,v:=range s.cache { if now.After(v.expires){delete(s.cache,k)} }; if len(s.cache)>=256 { for k:=range s.cache {delete(s.cache,k);break} } }
 s.cache[u]=entry{d,now.Add(5*time.Minute)}
 s.mu.Unlock()
 return d
}
func (s *service) diagnose(ctx context.Context,r,k string) report {
 out:=report{Resource:r,Kind:k,GeneratedAt:time.Now().UTC(),Datasets:map[string]dataset{},RPKI:[]validation{}}
 target:=r
 if k=="ip" {
  d:=s.fetch(ctx,"network-info",r,"");out.Datasets["network-info"]=d
  var n struct{ Prefix string }
  if json.Unmarshal(d.Data,&n)!=nil||n.Prefix=="" {return out}
  p,err:=netip.ParsePrefix(n.Prefix); a,_:=netip.ParseAddr(r)
  if err!=nil||!p.Contains(a){return out}; target=p.Masked().String()
 }
 endpoints:=[]string{"routing-status","prefix-overview"}
 if k=="asn" { endpoints=[]string{"as-overview","routing-status","announced-prefixes","asn-neighbours","as-routing-consistency"} }
 var wg sync.WaitGroup
 var mu sync.Mutex
 for _,ep:=range endpoints { wg.Add(1);go func(ep string){defer wg.Done();d:=s.fetch(ctx,ep,target,"");mu.Lock();out.Datasets[ep]=d;mu.Unlock()}(ep) };wg.Wait()
 // Exact origin pairs from routing-status only; never assume an enclosing prefix is announced.
 if k!="asn" {
  var routing struct{ Origins []struct{ Origin json.RawMessage } }
  if json.Unmarshal(out.Datasets["routing-status"].Data,&routing)==nil {
   for _,o:=range routing.Origins {
    a,kind,err:=normalize(strings.Trim(string(o.Origin),"\""))
    if err!=nil||kind!="asn"{continue}
    if len(out.RPKI)>=8{break}
    out.RPKI=append(out.RPKI,s.validate(ctx,a,target))
   }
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
 mux.HandleFunc("GET /{$}",func(w http.ResponseWriter,r *http.Request){b,_:=assets.ReadFile("index.html");w.Header().Set("Content-Type","text/html; charset=utf-8");_,_=w.Write(b)})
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
