package main

import (
 "context"
 "crypto/tls"
 "encoding/base64"
 "encoding/json"
 "fmt"
 "log/slog"
 "net"
 "net/http"
 "net/http/httptest"
 "os"
 "path/filepath"
 "strconv"
 "strings"
 "sync"
 "time"

 "github.com/actions/scaleset"
 "github.com/kunchenguid/runner-up/internal/config"
 "github.com/kunchenguid/runner-up/internal/coordinator"
 "github.com/kunchenguid/runner-up/internal/plan"
)

var ctx = context.Background()
func must(ok bool, message string, args ...any) { if !ok { panic(fmt.Sprintf(message,args...)) } }

type endpoint struct {
 mode string
 wait int
 reset bool
}
type emulator struct {
 mu sync.Mutex
 rest, graph endpoint
 noChecks, foreign, mismatch bool
 status string
 restN, graphN int
 acquires []int64
 server *httptest.Server
}
func (e *emulator) counts() (int,int) { e.mu.Lock(); defer e.mu.Unlock(); return e.restN,e.graphN }
func (e *emulator) serve(w http.ResponseWriter,r *http.Request) {
 e.mu.Lock(); defer e.mu.Unlock()
 w.Header().Set("Content-Type","application/json")
 answer:=func(v any){ must(json.NewEncoder(w).Encode(v)==nil,"encode response") }
 switch {
 case strings.HasSuffix(r.URL.Path,"/runners/registration-token"):
  w.WriteHeader(201); answer(map[string]string{"token":"synthetic-registration"}); return
 case strings.HasSuffix(r.URL.Path,"/actions/runner-registration"):
  enc:=base64.RawURLEncoding.EncodeToString
  tok:=enc([]byte(`{"alg":"HS256"}`))+"."+enc([]byte(fmt.Sprintf(`{"exp":%d}`,time.Now().Add(time.Hour).Unix())))+"."+enc([]byte("unsigned"))
  answer(map[string]string{"url":e.server.URL+"/tenant/1/","token":tok}); return
 case strings.HasSuffix(r.URL.Path,"/sessions") && r.Method=="POST":
  answer(map[string]any{"sessionId":"11111111-1111-1111-1111-111111111111","messageQueueUrl":e.server.URL+"/queue","messageQueueAccessToken":"synthetic-session"}); return
 case strings.Contains(r.URL.Path,"/sessions/") && r.Method=="DELETE":
  w.WriteHeader(204); return
 case strings.HasSuffix(r.URL.Path,"/acquirejobs"):
  var ids []int64; must(json.NewDecoder(r.Body).Decode(&ids)==nil,"acquire body")
  e.acquires=append(e.acquires,ids...)
  fmt.Printf("ACTIONS HTTP acquirejobs selected offered request IDs %v (emulator reports offers already taken)\n",ids)
  answer(map[string]any{"value":[]int64{}}); return
 }
 must(r.Header.Get("Authorization")=="Bearer synthetic-local-only","unexpected API authentication")
 isGraph:=r.URL.Path=="/graphql"
 ep:=e.rest
 if isGraph { e.graphN++; ep=e.graph } else { e.restN++ }
 if ep.mode=="rate" {
  if ep.reset { w.Header().Set("X-RateLimit-Remaining","0"); w.Header().Set("X-RateLimit-Reset",strconv.FormatInt(time.Now().Add(time.Duration(ep.wait)*time.Second).Unix(),10)) } else { w.Header().Set("Retry-After",strconv.Itoa(ep.wait)) }
  if isGraph { answer(map[string]any{"errors":[]any{map[string]string{"type":"RATE_LIMITED","message":"API rate limit exceeded"}}}) } else { w.WriteHeader(429); answer(map[string]string{"message":"Too many requests"}) }
  return
 }
 if ep.mode=="secondary" { w.WriteHeader(403); answer(map[string]string{"message":"You have exceeded a secondary rate limit. Please wait a few minutes."}); return }
 if ep.mode=="permission" { w.Header().Set("X-Accepted-GitHub-Permissions","actions=read"); w.WriteHeader(403); answer(map[string]string{"message":"Resource not accessible by integration"}); return }
 if isGraph {
  var q struct { Query string; Variables struct{ URL string } }
  must(json.NewDecoder(r.Body).Decode(&q)==nil,"query decode")
  page:=strings.TrimPrefix(q.Variables.URL,"https://github.com")
  fields:= "workflow file"
  if strings.Contains(q.Query,"checkSuite") { fields="check-suite status" }
  fmt.Printf("GRAPHQL HTTP run=%s fact=%s\n",page,fields)
  if e.noChecks && strings.Contains(q.Query,"checkSuite") {
   answer(map[string]any{"data":map[string]any{"resource":nil},"errors":[]any{map[string]string{"type":"FORBIDDEN","message":"Resource not accessible by integration"}}}); return
  }
  if e.mismatch { page="/octo-org/other/actions/runs/999" }
  resource:=map[string]any{"resourcePath":page}
  if strings.Contains(q.Query,"file {") {
   repo:="octo-org/app"; if e.foreign { repo="octo-org/policies" }
   path:=".github/workflows/release.yml"; if strings.HasSuffix(page,"/102") { path=".github/workflows/suite.yml" }
   resource["file"]=map[string]string{"path":path,"repositoryName":repo}
  }
  if strings.Contains(q.Query,"checkSuite") { resource["checkSuite"]=map[string]string{"status":strings.ToUpper(e.status)} }
  answer(map[string]any{"data":map[string]any{"resource":resource}}); return
 }
 idstr:=r.URL.Path[strings.LastIndex(r.URL.Path,"/")+1:]; id,_:=strconv.ParseInt(idstr,10,64)
 repo:="octo-org/app"; if e.mismatch { repo="octo-org/other" }
 answer(map[string]any{"id":id,"path":".github/workflows/release.yml","status":e.status,"repository":map[string]string{"full_name":repo}})
}
func start(e *emulator) { e.server=httptest.NewTLSServer(http.HandlerFunc(e.serve)) }
func sdk(e *emulator) *coordinator.GithubAPI {
 // Route the unmodified SDK's api.github.com connection to the disposable TLS emulator.
 // No response is synthesized by the transport: every request crosses localhost TCP/TLS.
 http.DefaultTransport=&http.Transport{TLSClientConfig:&tls.Config{InsecureSkipVerify:true},DialContext:func(c context.Context,network,address string)(net.Conn,error){ return (&net.Dialer{}).DialContext(c,network,e.server.Listener.Addr().String()) }}
 return coordinator.NewGitHubAPI(func(context.Context)(string,error){ return "synthetic-local-only",nil })
}
func closeAPI() { if t,ok:=http.DefaultTransport.(*http.Transport);ok { t.CloseIdleConnections() } }
func checkWorkflow(a *coordinator.GithubAPI,want string) {
 p,err:=a.RunWorkflow(ctx,"octo-org/app",101); fmt.Printf("RunWorkflow -> %q error=%v\n",p,err)
 must(p==want&&err==nil,"workflow got %q %v",p,err)
}
func checkClosed(a *coordinator.GithubAPI,want bool) {
 closed,err:=a.RunClosed(ctx,"octo-org/app",101); fmt.Printf("RunClosed -> closed=%v error=%v\n",closed,err)
 must(closed==want&&err==nil,"closed got %v %v",closed,err)
}
func expectCounts(e *emulator,r,g int) { rr,gg:=e.counts(); fmt.Printf("Observed HTTP requests REST=%d GraphQL=%d\n",rr,gg); must(rr==r&&gg==g,"want requests %d,%d got %d,%d",r,g,rr,gg) }

type actions struct { session *scaleset.MessageSessionClient; client *scaleset.Client }
func (a actions) AcquireJobs(c context.Context,ids []int64)([]int64,error){ return a.session.AcquireJobs(c,ids) }
func (a actions) GenerateJIT(c context.Context,n,w string)(string,int,error){ panic("emulator acquired no jobs, so generation must not happen") }
func (a actions) RemoveRunner(c context.Context,id int64)error{return a.client.RemoveRunner(c,id)}
func job(id int64,name string,ago time.Duration) plan.Job {
 now:=time.Now()
 return plan.Job{Target:"octo-org/app",Repo:"octo-org/app",Pool:"ru-linux",Name:name,RunID:id,Workflow:"octo-org/app/.github/workflows/verify.yml@refs/heads/main",QueueTime:now.Add(-ago),SeenAt:now,HeardAt:now}
}
func service(root string,jobs []plan.Job,place bool,a *coordinator.GithubAPI) (*coordinator.Service,*config.Config) {
 must(os.MkdirAll(root,0700)==nil,"state dir")
 cfg:=&config.Config{StateDir:root,GitHub:config.GitHub{Repos:[]string{"octo-org/app"}},Pools:[]config.Pool{{Label:"ru-linux"}}}
 if place { cfg.Order=[]string{"workflow:release"};cfg.Machines=[]config.Machine{{Name:"box",SSH:[]string{"local-unused"},Places:[]config.Place{{ID:"box-1",Provider:config.ProviderDocker,Pools:[]string{"ru-linux"},Cores:2,MemoryMB:1024}}}} }
 must(config.WriteJSON(filepath.Join(root,"state.json"),coordinator.SavedState{Waiting:jobs})==nil,"seed saved queue")
 s,err:=coordinator.NewService(cfg,slog.New(slog.NewTextHandler(os.Stdout,nil)),nil);must(err==nil,"service: %v",err)
 s.WorkflowReader=a.RunWorkflow;s.RunReader=a.RunClosed
 return s,cfg
}
func readState(cfg *config.Config) coordinator.SavedState { var st coordinator.SavedState; must(config.ReadJSON(filepath.Join(cfg.StateDir,"state.json"),&st)==nil,"read persisted state"); return st }

func main() {
 root:=os.Args[1]
 original:=http.DefaultTransport
 defer func(){ closeAPI(); http.DefaultTransport=original }()
 fmt.Println("LIVE LOCAL VALIDATION: real coordinator SDK and Service, synthetic GitHub/Actions HTTPS emulator, no tenant access")
 // 1: REST preference and permission refusal isolation.
 {
 fmt.Println("\nSCENARIO 1: REST-first and non-rate 403 isolation")
 e:=&emulator{status:"completed",noChecks:true};start(e);a:=sdk(e)
 checkWorkflow(a,".github/workflows/release.yml");checkClosed(a,true);expectCounts(e,2,0)
 e.rest=endpoint{mode:"permission"}
 for i:=0;i<2;i++ { _,err:=a.RunWorkflow(ctx,"octo-org/app",101);fmt.Printf("permission refusal -> %v\n",err);must(err!=nil,"403 must fail") }
 expectCounts(e,4,0)
 e.rest=endpoint{};checkWorkflow(a,".github/workflows/release.yml");expectCounts(e,5,0)
 closeAPI();e.server.Close()
 }
 // 2: Actual service placement ranking and closed-run cleanup.
 {
 fmt.Println("\nSCENARIO 2: REST refusal preserves top-level ranking and cancelled-run cleanup")
 e:=&emulator{rest:endpoint{mode:"rate",wait:1500,reset:true},status:"completed"};start(e);a:=sdk(e)
 newest:=job(101,"verify",time.Minute); newest.RequestID=9101
 older:=job(102,"older-suite",time.Hour);older.RequestID=9102
 s,cfg:=service(filepath.Join(root,"ordering"),[]plan.Job{newest,older},true,a)
 client,err:=scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{GitHubConfigURL:e.server.URL+"/octo-org/app",PersonalAccessToken:"synthetic-local-only",SystemInfo:scaleset.SystemInfo{System:"runner-up",Subsystem:"live-local"}},scaleset.WithRetry(scaleset.RetryConfig{Max:0}),scaleset.WithHTTPClient(e.server.Client()));must(err==nil,"actions client: %v",err)
 session,err:=client.MessageSessionClient(ctx,1,"live-local");must(err==nil,"session: %v",err)
 s.AddSet("octo-org/app","ru-linux",actions{session:session,client:client})
 s.Place(ctx)
 must(len(e.acquires)>0&&e.acquires[0]==9101,"top-level release workflow must choose newer verify first, got %v",e.acquires)
 fmt.Printf("PERSISTED ordering queue remaining=%d; first acquisition=%d, expected release-run verify #9101 ahead of older suite #9102\n",len(readState(cfg).Waiting),e.acquires[0])
 must(session.Close(ctx)==nil,"close session")
 // Fresh persisted queue, still using the very same REST-refused SDK.
 closed:=job(103,"cancelled-job",time.Hour);closed.Assigned=true;closed.HeardAt=time.Now().Add(-11*time.Minute)
 open:=job(104,"open-job",time.Hour);open.Assigned=true;open.HeardAt=time.Now().Add(-11*time.Minute)
 s,cfg=service(filepath.Join(root,"closed"),[]plan.Job{closed},false,a);s.Place(ctx)
 must(len(readState(cfg).Waiting)==0,"cancelled job persisted")
 restarted,err:=coordinator.NewService(cfg,slog.New(slog.NewTextHandler(os.Stdout,nil)),nil);must(err==nil,"restart: %v",err);restarted.RunReader=a.RunClosed;restarted.Place(ctx)
 must(len(readState(cfg).Waiting)==0,"cancelled job reappeared")
 fmt.Println("PERSISTED closed-run queue waiting=0, still 0 after NewService restart")
 e.status="in_progress";s,cfg=service(filepath.Join(root,"open"),[]plan.Job{open},false,a);s.Place(ctx)
 must(len(readState(cfg).Waiting)==1,"open job incorrectly removed");fmt.Println("PERSISTED open-run queue waiting=1")
 e.graph=endpoint{mode:"permission"};s,cfg=service(filepath.Join(root,"unread"),[]plan.Job{open},false,a);s.Place(ctx)
 must(len(readState(cfg).Waiting)==1,"unread job incorrectly removed");fmt.Println("PERSISTED unread-run queue waiting=1")
 rr,gg:=e.counts();must(rr==1&&gg==5,"shared cooldown per service facts expected 1,5 got %d,%d",rr,gg);expectCounts(e,1,5)
 closeAPI();e.server.Close()
 }
 // 3: GraphQL checkSuite! non-null propagation and identity guards.
 {
 fmt.Println("\nSCENARIO 3: permission-isolated workflow selection and mismatched-fact guards")
 e:=&emulator{rest:endpoint{mode:"secondary"},status:"completed",noChecks:true};start(e);a:=sdk(e)
 checkWorkflow(a,".github/workflows/release.yml")
 closed,err:=a.RunClosed(ctx,"octo-org/app",101);fmt.Printf("checkSuite! forbidden nulls resource -> closed=%v error=%v\n",closed,err);must(!closed&&err!=nil,"must not infer closure")
 checkWorkflow(a,".github/workflows/release.yml");expectCounts(e,1,3)
 e.foreign=true
 p,err:=a.RunWorkflow(ctx,"octo-org/app",101);fmt.Printf("foreign workflow repository -> %q error=%v\n",p,err);must(err!=nil&&p=="","foreign file accepted")
 e.foreign=false;e.noChecks=false;e.mismatch=true
 closed,err=a.RunClosed(ctx,"octo-org/app",101);fmt.Printf("GraphQL wrong resource identity -> closed=%v error=%v\n",closed,err);must(!closed&&err!=nil,"wrong run accepted")
 closeAPI();e.server.Close()
 e=&emulator{status:"completed",mismatch:true};start(e);a=sdk(e)
 closed,err=a.RunClosed(ctx,"octo-org/app",101);fmt.Printf("REST wrong repository -> closed=%v error=%v\n",closed,err);must(!closed&&err!=nil,"wrong REST repo accepted");expectCounts(e,1,0)
 closeAPI();e.server.Close()
 }
 // 4 and 5: real wall-clock cooldowns, both orders, and visible bounded deadlines.
 type pending struct { e *emulator; a *coordinator.GithubAPI; restFirst bool }
 var checks []pending
 fmt.Println("\nSCENARIOS 4-5: independent refusals, real minute expiry, bounded deadlines")
 for _,restFirst:=range []bool{false,true} {
  r,g:=120,0;if restFirst { r,g=0,120 }
  e:=&emulator{rest:endpoint{mode:"rate",wait:r},graph:endpoint{mode:"rate",wait:g},status:"completed"};start(e);a:=sdk(e)
  _,err:=a.RunClosed(ctx,"octo-org/app",101);must(err!=nil,"both refused must fail")
  _,err=a.RunClosed(ctx,"octo-org/app",101);fmt.Printf("cooldown restFirst=%v -> %v\n",restFirst,err);must(err!=nil,"cooldown must fail");expectCounts(e,1,1)
  checks=append(checks,pending{e,a,restFirst})
 }
 // An excessive wait is exposed as bounded deadlines without waiting an hour.
 e:=&emulator{rest:endpoint{mode:"rate",wait:7200},graph:endpoint{mode:"rate",wait:7200},status:"completed"};start(e);a:=sdk(e)
 _,err:=a.RunClosed(ctx,"octo-org/app",101);must(err!=nil,"excess waits must refuse")
 before:=time.Now();_,err=a.RunClosed(ctx,"octo-org/app",101);must(err!=nil,"both held")
 msg:=err.Error();fmt.Printf("excessive 7200-second waits -> %s\n",msg)
 for _,marker:=range []string{"REST until ","GraphQL until "} { _,tail,ok:=strings.Cut(msg,marker);must(ok,"missing deadline");stamp:=strings.Split(tail,",")[0];until,parseErr:=time.Parse(time.RFC3339,stamp);must(parseErr==nil,"deadline parse %s",stamp);remaining:=until.Sub(before);must(remaining>59*time.Minute&&remaining<=time.Hour,"upper bound violated: %v",remaining) }
 expectCounts(e,1,1);closeAPI();e.server.Close()
 fmt.Println("Waiting 61 seconds of real wall-clock time; no injected clock or product substitution")
 time.Sleep(61*time.Second)
 for _,p:=range checks {
  // Re-route the default HTTP transport, retaining each SDK's own cooldown state.
  closeAPI(); _ = sdk(p.e)
  p.e.rest=endpoint{};p.e.graph=endpoint{}
  checkClosed(p.a,true)
  if p.restFirst { expectCounts(p.e,2,1) } else { expectCounts(p.e,1,2) }
  fmt.Printf("RESUMED restFirst=%v: only expired API sent a request; other API remains held\n",p.restFirst)
  closeAPI();p.e.server.Close()
 }
 fmt.Println("ALL LIVE LOCAL SCENARIOS PASSED")
}
