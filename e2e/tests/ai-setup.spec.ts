import { test, expect } from "@playwright/test";
import { mockAIInvestigation } from "../fixtures/ai-investigate.ts";
import { mockAIOverview } from "../fixtures/ai-governance.ts";

test.use({ storageState: { cookies: [], origins: [] } });

test("Local model setup stays on the approved revision without provider requests", async ({ page }) => {
  await mockAIInvestigation(page);
  const connection = {
    id: "local-route",
    kind: "lm-studio",
    revision: 3,
    shared: true,
    hasCredential: true,
    endpoint: "https://models.example/v1",
    trustRef: "internal",
  };
  const report = {
    routeId: connection.id, routeRev: 3, model: "org/demo", streaming: true, contextLimit: 8192,
  };
  const posts: string[] = [];
  await page.route("**/api/v1/ai/admin/**", async (req) => {
    const path = new URL(req.request().url()).pathname.split("/admin/")[1];
    if (req.request().method() !== "GET") posts.push(path);
    const data: Record<string, unknown> = {
      connections: [connection],
      policies: { clusterId: "local", bindingId: "b", generation: "local", revision: 1, grants: [] },
      models: { capabilities: [report, { ...report, routeRev: 2, model: "retired" }] },
    };
    await req.fulfill({ json: { data: data[path] ?? [] } });
  });
  await mockAIOverview(page);
  await page.goto("/ai/operations#governance");
  await page.getByRole("button", { name: "Change model" }).click();
  await expect(page.getByLabel("Verified models")).toHaveValue("org/demo");
  await expect(page.getByLabel("Verified models")).not.toContainText("retired");
  await page.getByLabel("Enter model ID manually").fill("org\\custom");
  await expect(page.getByText(/forward slash/)).toBeVisible();
  await expect(page.getByRole("button", { name: "Use this model" })).toBeDisabled();
  await page.getByLabel("Enter model ID manually").fill("org/custom");
  await page.getByRole("button", { name: "Use this model" }).click();
  await page.getByText(/Operator instructions for org\/custom/).click();
  await expect(page.getByLabel("Model report template")).toContainText('"connectionRevision": 3');
  await expect(page.getByLabel("Provider approval template")).toContainText('"model": "org/custom"');
  await expect(page.getByText(/import-ai-model/)).toBeVisible();
  // Real text insertion exercises browser truncation, unlike a synthetic change event.
  const manual = page.getByLabel("Enter model ID manually");
  const tagged = "demo:" + "a".repeat(251);
  await manual.focus();
  await page.keyboard.insertText(tagged);
  await expect(manual).toHaveValue(tagged);
  await page.keyboard.insertText("b");
  await expect(page.getByText(/at most 256 characters/)).toBeVisible();
  await expect(page.getByRole("button", { name: "Use this model" })).toBeDisabled();
  await manual.press("Backspace");
  await page.getByRole("button", { name: "Use this model" }).click();
  await expect(page.getByLabel("Model report template")).toContainText(`"model": "${tagged}"`);
  await expect(page.getByLabel("Provider approval template")).toContainText(`"model": "${tagged}"`);
  expect(posts).toEqual([]);
});
for (const review of [false, true]) {
  test(
    "Saved Anthropic connection to " + (review ? "change review" : "investigation") + " preview",
    async ({ page }) => {
      const ai = await mockAIInvestigation(page);
      const selected = review ? ai.reviewer : ai.sre;
      const level = review ? 2 : 1;
      if (review) selected.agentId = "deployment";
      const route = {
        id: "r",
        kind: "anthropic",
        shared: true,
        revision: 1,
        hasCredential: true,
        endpoint: "https://api.anthropic.com",
      };
      const policy = {
        clusterId: "local",
        generation: "local",
        bindingId: "b",
        revision: 1,
        grants: [],
      };
      const resource = { metadata: { name: "web", namespace: "dev", uid: "local-deploy-uid" } };
      const agent = {
        id: "sre",
        revision: 1,
        activeRev: 1,
        state: "published",
        config: {
          name: "SRE",
          maxLevel: 1,
          tools: ["dependency-graph", "deployment-status"].map((id) => ({ id, version: 1 })),
        },
      };
      const model = {
        model: "fixture-model",
        routeId: "r",
        routeRev: 1,
        streaming: true,
        contextLimit: 8192,
        observedAt: new Date().toISOString(),
        tools: null,
        usageSupport: true,
        structuredOutput: null,
      };
      let verified = false;
      let tests = 0;
      let inCatalog = false;
      let bytes = "1";
      const budgets: unknown[] = [];
      const verify = "/ai/admin/models/verify";
      await page.route("**/api/v1/**", async (req) => {
        const request = req.request();
        const path = new URL(request.url()).pathname.slice("/api/v1".length);
        const data = (data: unknown) => req.fulfill({ json: { data } });
        if (path === "/resources/namespaces") return data([{ metadata: { name: "dev" } }]);
        if (path === "/resources/deployments/dev") return data([resource]);
        if (path === "/ai/operations")
          return data({
            admin: true,
            paused: false,
            clusterId: "local",
            generation: "local",
            pressure: {
              lastWorkerAt: new Date().toISOString(),
              lastInteractiveWorkerAt: new Date().toISOString(),
            },
          });
        if (!path.startsWith("/ai/admin/")) return req.fallback();
        const body = request.postDataJSON();
        switch (path) {
          case "/ai/admin/connections":
            return data([route]);
          case "/ai/admin/policies":
            if (body) {
              policy.grants = body.grants;
              policy.revision++;
              Object.assign(selected, {
                grantId: body.grants[0].id,
                assignmentId: body.grants[0].assignments[0].id,
                routeId: route.id,
                model: model.model,
                strict: true,
                profile: "restricted",
              });
            }
            return data(policy);
          case "/ai/admin/budgets":
            if (body) budgets.push(body);
            return data(budgets);
          case "/ai/admin/agents":
            return data([
              agent,
              {
                ...agent,
                id: "deployment",
                config: { ...agent.config, name: "Deployment", maxLevel: 2 },
              },
            ]);
          case "/ai/admin/models":
            return data({ capabilities: verified ? [model] : [], gatewayOnly: false });
          case "/ai/admin/models/discover":
            return data({ models: [model], manual: false, partial: false });
          case verify:
            if (!body.confirmation)
              return data({
                confirmation: "single-use",
                destination: "api.anthropic.com",
                prompt: "Reply with exactly OK.",
                inputTokens: 512,
                outputTokens: 32,
                bytes: 1024,
                expiresAt: new Date(Date.now() + 60000).toISOString(),
              });
            expect(body.confirmation).toBe("single-use");
            tests++;
            verified = true;
            return data({ verified: true, usageKnown: !review });
          case "/ai/admin/models/readiness":
            return data({
              providerBound: true,
              minimumBytes: 500,
              inCatalog,
              level,
              model,
              agentId: selected.agentId,
              agentRev: 1,
              fields: selected.fields,
              tools: selected.tools,
              targets: ["apps/v1/deployments/dev/web/local-deploy-uid"],
              expiresAt: new Date(Date.now() + 60000).toISOString(),
              capacity: { tokens: "8200", calls: "3", bytes, requiresPrice: false },
              byteCeiling: 1048576,
            });
          default:
            return data([]);
        }
      });
      await page.goto("/settings/ai");
      await page.getByRole("link", { name: "Governance", exact: true }).click();
      const click = (name: string) => page.getByRole("button", { name, exact: true }).click();
      await expect(page.getByText("Key saved", { exact: true })).toBeVisible();
      await click("Find models");
      await click("Fetch models");
      await page.getByLabel("Discovered models").selectOption(model.model);
      await click("Set limits");
      await click("Fill in example limits");
      await click("Create budget");
      await expect(page.getByText("Window active")).toBeVisible();
      await click("Choose access");
      await expect(page.getByLabel("Model", { exact: true })).toHaveValue(model.model);
      if (review) await page.getByLabel("Purpose").selectOption("change");
      await click("Browse namespaces");
      await page.getByRole("combobox", { name: "Namespace", exact: true }).selectOption("dev");
      await page.getByLabel("Deployment dev/web").check();
      await click("Save grant");
      await expect(page.getByText("Review before test", { exact: true })).toBeVisible();
      expect(policy.grants[0]).toMatchObject({
        routeId: "r",
        rules: [
          {
            actorIds: ["alice"],
            maxLevel: level,
            strict: true,
            targets: ["apps/v1/deployments/dev/web/local-deploy-uid"],
          },
        ],
      });
      await page.reload();
      await click("Verify model");
      await click("Review test");
      await click("Cancel test");
      expect(tests).toBe(0);
      await click("Review test");
      await click("Approve and run once");
      await expect(page.getByText("Streaming verified", { exact: true })).toBeVisible();
      if (review) await expect(page.getByText(/provider did not report usage/)).toBeVisible();
      const openDeployment = page.getByRole("button", { name: "Open deployment" });
      await click("Check access");
      await expect(page.getByText(/outside the model picker/)).toBeVisible();
      await expect(openDeployment).toHaveCount(0);
      inCatalog = true;
      await click("Check access");
      await expect(page.getByText(/remaining budget cannot cover/)).toBeVisible();
      await expect(openDeployment).toHaveCount(0);
      bytes = "2000000";
      await click("Check access");
      await expect(openDeployment).toBeVisible();
      expect(tests).toBe(1);
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(
        true,
      );
      await click("Open deployment");
      await click(review ? "Review change with AI" : "Investigate");
      const panel = page.getByRole("dialog", { name: "AI assistant" });
      expect(ai.starts).toHaveLength(0);
      await panel.getByRole("button", { name: "Send", exact: true }).click();
      await expect(panel.getByRole("region", { name: "Review transfer" })).toContainText(
        "apps/v1/deployments/dev/web/local-deploy-uid",
      );
      expect(ai.starts).toMatchObject([
        {
          assignmentId: selected.assignmentId,
          grantId: selected.grantId,
          tool: review ? "deployment-status" : "dependency-graph",
        },
      ]);
      expect(ai.approved).toEqual([]);
    },
  );
}

test("personal-key selection binds the user's key to the shared template",async({page})=>{
  await mockAIInvestigation(page);
  const model={accessId:"personal",accessRev:2,routeId:"template",routeRev:3,model:"demo",billing:"personal_key",dataScope:"chat",endpoint:"https://models.example/v1",needsKey:true};
  const writes:object[]=[];
  await page.route("**/api/v1/ai/me/**",route=>{
    const path=new URL(route.request().url()).pathname.split("/").pop();
    if(path==="models")return route.fulfill({json:{data:{governed:false,defaultRevision:0,models:[model]}}});
    if(path==="connections")return route.fulfill({json:{data:[{id:"own",revision:5,templateId:"template",templateRev:3,hasCredential:true,shared:false}]}});
    if(path==="default-model"){
      writes.push(route.request().postDataJSON());
      return route.fulfill({json:{data:{revision:1}}});
    }
    return route.fallback();
  });
  await page.goto("/settings/ai-preferences");
  await expect(page.getByText(/Your personal key pays/)).toBeVisible();
  await page.getByRole("button",{name:"Use model"}).press("Enter");
  await expect.poll(()=>writes).toEqual([{operationId:expect.any(String),accessId:"personal",accessRev:2,revision:0,routeId:"own",routeRev:5}]);
});

test("fresh administrator connects once and selects a private model without a governance checklist",async({page})=>{
  await page.setViewportSize({width:390,height:844});
  await mockAIInvestigation(page);
  const endpoint="https://models.example/v1";
  const connection={id:"template",shared:true,revision:1,kind:"lm-studio",owned:true,hasCredential:true,endpoint};
  const access={accessId:"self",accessRev:1,provider:"lm-studio",endpoint,routeId:"template",routeRev:1,model:"org/demo",owned:true,billing:"shared_credential",dataScope:"summaries"};
  const writes:string[]=[];
  let saved=false,selected=false;
  await page.route("**/api/v1/ai/**",route=>{
    const req=route.request();
    const path=new URL(req.url()).pathname.split("/ai/")[1];
    const data=(data:unknown)=>route.fulfill({json:{data}});
    if(req.method()!=="GET") writes.push(path);
    if(path==="me/models")return data({models:selected?[access]:[],governed:false,gatewayOnly:false,defaultRevision:selected?1:0,defaultAccessId:selected?"self":undefined,defaultAccessRev:selected?1:undefined});
    if(path==="admin/connections"){
      if(req.method()==="POST"){saved=true;return data(connection)}
      return data(saved?[connection]:[]);
    }
    if(path==="admin/model-access"){
      expect(req.postDataJSON()).toMatchObject({audience:[],billing:"shared_credential",dataScope:"summaries",model:access.model,routeId:"template",routeRev:1});
      return data(access);
    }
    if(path==="me/default-model"){selected=true;return data({revision:1})}
    return route.fallback();
  });
  await page.goto("/settings/ai");
  await page.getByRole("button",{name:"Add connection"}).press("Enter");
  await page.getByRole("combobox",{name:"Provider",exact:true}).selectOption("lm-studio");
  await page.getByLabel("Endpoint",{exact:true}).fill(endpoint);
  await page.getByLabel("API key",{exact:true}).fill("synthetic");
  await page.getByRole("button",{name:"Save connection"}).press("Enter");
  await page.getByLabel("Model ID",{exact:true}).fill(access.model);
  await expect(page.getByText(/Only you · Chat and summaries/)).toBeVisible();
  await expect(page.getByRole("tab",{name:"Cluster grants"})).toHaveCount(0);
  await page.getByRole("button",{name:"Use model"}).press("Enter");
  await page.getByRole("link",{name:"Open AI workspace"}).press("Enter");
  await expect(page.getByRole("textbox",{name:"Message"})).toBeEnabled();
  expect(writes).toEqual(["admin/connections","admin/model-access","me/default-model"]);
});

test("Review saved Local SRE access, investigate and restore without entering a key", async ({page})=>{
 await page.setViewportSize({width:390,height:820});
 const {sre}=await mockAIInvestigation(page);
 const target="apps/v1/deployments/dev/web/local-deploy-uid";
 const endpoint="https://models.example/v1";
 const model={...sre,agentName:"Local SRE",agentId:crypto.randomUUID(),profile:"restricted",model:"meta/muse-glimmer-1.5",strict:true,defaultFor:["workload"],autoReadWorkload:true};
 const {grantId,assignmentId,routeId,routeRev}=model;
 const scope={...model,endpoint,provider:"lm-studio",automaticWorkload:true,actorIds:["alice"],namespaces:["dev"],targets:[target],denies:0,budgetRequired:true,budgets:[{id:"daily",startsAt:new Date().toISOString(),endsAt:model.expiresAt,calls:"25",tokens:"1024000",bytes:"8000000"}]};
 const binding={bindingId:"binding",generation:"local"};
 let revision=1;
 const calls:string[]=[];
 await page.route("**/api/v1/ai/admin/**",async route=>{
   const path=new URL(route.request().url()).pathname.split("/admin/")[1];
   const reviewed=revision===2;
   const data:Record<string,unknown>={
    connections:[{id:routeId,kind:"lm-studio",endpoint,revision:routeRev,shared:true,hasCredential:true}],
    policies:{...binding,clusterId:"local",revision,grants:[{id:grantId,routeId,routeRev,rules:[],assignments:[{...model,id:assignmentId}]}]},
    models:{reviewed:reviewed?[{grantId,assignmentId,policyRev:revision}]:[],capabilities:[]}
   };
   if(route.request().method()!=="GET"){
    calls.push(path);
    const body=route.request().postDataJSON();
    if(path==="model-access/preview"){
     expect(body).toEqual({grantId,assignmentId,reverse:reviewed,changes:[]});
     data[path]={...body,...binding,policyRev:revision,routeRev,digest:"proof",expiresAt:model.expiresAt,changes:reviewed?["restore"]:[],available:[],before:scope,after:scope};
    }else if(path==="model-access/apply"){
     expect(body).toMatchObject({grantId,assignmentId,policyRev:revision,digest:"proof",routeRev,reverse:reviewed,confirmed:reviewed?["restore"]:[]});
     data[path]={policyRev:++revision,reverse:reviewed};
    }
   }
   await route.fulfill({json:{data:data[path]??[]}});
 });
 await mockAIOverview(page);
 await page.goto("/ai/operations#governance");
 const button=(name:string)=>page.getByRole("button",{name,exact:true});
 await button("Review simpler setup").press("Enter");
 const review=page.getByRole("region",{name:"Existing model access"});
 await expect(review).toContainText(target);
 await expect(review).toContainText("25 calls");
 await expect(review).toContainText(endpoint);
 expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
 await button("Apply simpler setup").press("Enter");
 await expect(button("Review previous setup")).toBeVisible();
 const id=crypto.randomUUID(), jobId=crypto.randomUUID();
 const starts:object[]=[];
 await page.route("**/api/v1/ai/me/settings",route=>route.fulfill({json:{data:{models:[{...model,policyRev:revision,reviewedEndpoint:endpoint}]}}}));
 await page.route("**/api/v1/ai/investigations",route=>{
   starts.push(route.request().postDataJSON());
   return route.fulfill({json:{data:{id}}});
 });
 await page.route("**/api/v1/ai/investigations/"+id,route=>route.fulfill({json:{data:{
   id,jobId,target,state:"complete",intent:"investigate",agentId:model.agentId,agentRev:1,level:1,
   scope:{...scope,clusterId:"local",generation:"local"},
   messages:[{role:"assistant",content:" ready".repeat(2979)+" verified"}],
   evidence:[{id:crypto.randomUUID(),kind:"graph",target,incomplete:true,text:'{"nodeCount":1,"edgeCount":0}',observedAt:new Date().toISOString()}]
 }}}));
 await page.goto("/workloads/deployments/dev/web");
 await button("Investigate").press("Enter");
 const panel=page.getByRole("dialog",{name:"AI assistant"});
 await expect(panel).toContainText(endpoint);
 await panel.getByRole("textbox",{name:"Message"}).press("Enter");
 await expect(panel).toContainText("ready verified");
 await expect(panel).toContainText("Some dependencies could not be verified");
 await expect(panel.getByRole("region",{name:"Review transfer"})).toHaveCount(0);
 expect(starts).toEqual([expect.objectContaining({grantId,assignmentId,policyRev:2,target})]);
 await page.goto("/ai/operations#governance");
 await button("Review previous setup").click();
 await review.getByRole("checkbox",{name:/Confirm/}).check();
 await button("Restore previous setup").click();
 await expect(button("Review simpler setup")).toBeVisible();
 expect(calls).toEqual(["model-access/preview","model-access/apply","model-access/preview","model-access/apply"]);
});
