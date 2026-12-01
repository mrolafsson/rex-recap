-- rex-recap for Rex: your coding agents in a floating pane, with a recap of
-- where each one got to, written while you were away.
--
-- The rex-recap binary does the work: it lists the agents, writes the
-- recaps, and draws the list. This module adds the actions and opens its
-- pane.
--
-- In ~/.config/rex/init.lua:
--
--   require("rex-recap").setup{ key = "cmd+shift+r" }
--
-- setup options:
--   bin     the rex-recap binary (default "rex-recap", found on your login
--           shell's PATH)
--   key     a key for Recap: Toggle, or a list of them (default none: use
--           the command palette)
--   go_key    a key for Recap: Go to Agent… (default none)
--   reply_key a key for Recap: Reply to Agent… (default none)
--
-- key is bound to a function the server runs, not to the action: Rex for
-- iOS passes keys on to the server but doesn't run actions bound to them.
-- go_key and reply_key ask in the palette, which a function bound to a key
-- can't, so they're bound to their actions, and don't work on iOS.
--   bounds  { x, y, w, h } of the floating pane, as fractions of the window
--           (default { 0.1, 0.08, 0.8, 0.8 })

local M = {}

M.options = {
  bin = "rex-recap",
  key = nil,
  go_key = nil,
  reply_key = nil,
  bounds = { 0.1, 0.08, 0.8, 0.8 },
}

local SHELL = "com.superlogical.terminal.shell"
-- The toggle finds the popup's pane by this label.
local LABEL = "rex-recap"

local function fail(message)
  error("rex-recap: " .. message, 0)
end

local function check(result, err)
  if result == nil then fail(tostring(err)) end
  return result
end

-- Where things are: the window holding the focused block, and every popup
-- in the session with its window.
--
-- Each app keeps its own idea of which tab is showing, so the session's
-- active window isn't always the one in front of you. The window that
-- holds the block the key was pressed in is.
local function survey(ctx)
  local view = check(rex.session.view{ session_id = ctx.session_id })
  local here, popups = nil, {}
  for _, w in ipairs(view.windows or {}) do
    for _, layer in ipairs(w.layers or {}) do
      for _, b in ipairs(layer.blocks or {}) do
        if b.block_id == ctx.block_id then here = w.window_id end
        if b.label == LABEL then
          popups[#popups + 1] = { block_id = b.block_id, window_id = w.window_id }
        end
      end
    end
  end
  return here, popups
end

local function close_block(ctx, block_id)
  check(rex.call("block.close", { session_id = ctx.session_id, block_id = block_id }))
end

-- The popup is a terminal running the binary. RECAP_HOST says it's under
-- Rex, whatever else its environment carries. RECAP_CLIENT is the app it was
-- opened from: going to an agent asks that app to show the agent's tab,
-- since each app keeps its own.
local function command(ctx, args)
  local cmd = { "env", "RECAP_HOST=rex" }
  if ctx.client_id and (ctx.origin == "key" or ctx.origin == "palette") then
    cmd[#cmd + 1] = "RECAP_CLIENT=" .. ctx.client_id
  end
  cmd[#cmd + 1] = M.options.bin
  cmd[#cmd + 1] = "picker"
  if args and args.demo then cmd[#cmd + 1] = "--demo" end
  return cmd
end

-- ── Command palette ────────────────────────────────────────────────────────
-- Go to Agent and Reply to Agent ask in Rex's own palette (rex.ui.pick and
-- rex.ui.input) instead of the popup: the binary lists the agents as items,
-- then goes to or replies to the one picked.

-- run runs the binary with args and returns what it printed. Through the
-- login shell, so bin is found on the same PATH as the popup's.
local function run(ctx, args)
  local env = { RECAP_HOST = "rex" }
  if ctx.client_id and (ctx.origin == "key" or ctx.origin == "palette") then
    env.RECAP_CLIENT = ctx.client_id
  end
  local argv = { os.getenv("SHELL") or "/bin/sh", "-lc", 'exec "$0" "$@"', M.options.bin }
  for _, a in ipairs(args) do argv[#argv + 1] = a end
  local r, err = rex.exec(argv, { env = env, cwd = os.getenv("HOME"), timeout = 30 })
  if r == nil then fail(tostring(err)) end
  if not r.ok then
    local msg = (r.stderr or ""):gsub("^%s+", ""):gsub("%s+$", ""):gsub("^herdr%-recap: ", "")
    fail(msg ~= "" and msg or ("exited with " .. tostring(r.code)))
  end
  return r.stdout
end

-- pick_agent asks which agent, and returns its item, or nil if cancelled.
local function pick_agent(ctx, title, waiting)
  if not (rex.ui and rex.ui.pick) then
    fail("the Rex server running this action is too old to ask in the palette (no rex.ui): update Rex on that server, or use Recap: Toggle")
  end
  local items = check(rex.json.decode(run(ctx, { "items", waiting and "--waiting" or "--waiting=false" })))
  if #items == 0 then
    fail(waiting and "no agent is waiting on you" or "no agents running")
  end
  -- Only what rex.ui.pick knows: stage, since and host are for ordering.
  local rows = {}
  for i, item in ipairs(items) do
    rows[i] = { id = item.id, title = item.title, subtitle = item.subtitle,
                detail = item.detail, icon = item.icon }
  end
  local id = rex.ui.pick{ title = title, placeholder = "Filter agents", items = rows }
  if id == nil then return nil end
  for _, item in ipairs(items) do
    if item.id == id then return item end
  end
end

local TERMINAL = "com.superlogical.terminal"

local function remote(agent) return agent.host and agent.host ~= "" end

-- Go to an agent. One here: focus its pane, then have the app you're in
-- show its tab (rex.client.queue asks the app that ran the action, so no
-- process starts and Remote Control isn't needed). One on another host:
-- the binary does it through that host, with rex -S, since an app takes a
-- session to show only from the session's own server, and passes an
-- action's calls on to other servers only for its home server. That needs
-- Remote Control on in the app.
function M.go(ctx)
  local agent = pick_agent(ctx, "Go to agent", false)
  if agent == nil then return { cancelled = true } end
  if remote(agent) then
    run(ctx, { "go", agent.id, agent.session, agent.window })
  else
    check(rex.call("session.focus_block", { session_id = agent.session, block_id = agent.block }))
    rex.client.queue("session.select", { session_id = agent.session, window_id = agent.window })
  end
  return { agent = agent.id }
end

-- write types data into a pane here.
local function write(agent, data)
  check(rex.block.call(TERMINAL, "write", {
    session_id = agent.session, block_id = agent.block, data = data,
  }))
end

function M.reply(ctx)
  local agent = pick_agent(ctx, "Reply to agent", true)
  if agent == nil then return { cancelled = true } end
  local question = agent.subtitle and agent.subtitle:match("^%? (.*)")
  local text = rex.ui.input{
    title = "Reply to " .. agent.title,
    placeholder = question or "Your reply",
    confirm = "Send",
  }
  if text == nil or text:match("^%s*$") then return { cancelled = true } end
  -- Pasted (bracketed, so a newline in it doesn't send it early), then
  -- enter, a moment apart so the agent takes the paste first. Config Lua
  -- has no rex.sleep.
  if remote(agent) then
    run(ctx, { "reply", agent.id, text })
  else
    write(agent, "\27[200~" .. text .. "\27[201~")
    rex.exec({ "sleep", "0.08" })
    write(agent, "\r")
  end
  return { agent = agent.id }
end

-- items is this server's agents, for rex-recap on another host to list
-- with its own: `rex -S HOST do recap_items waiting=true`. Returned as the
-- JSON the binary printed, so an empty list stays a list.
function M.items(ctx, args)
  return { json = run(ctx, { "items", "--local", (args and args.waiting) and "--waiting" or "--waiting=false" }) }
end

-- window_id nil means the session's active window.
function M.open(ctx, args, window_id)
  local result = check(rex.session.new_layer{
    session_id = ctx.session_id,
    window_id = window_id,
    bounds = M.options.bounds,
    focus = true,
    layout = rex.layout.block{
      flavor = SHELL,
      label = LABEL,
      options = { command = command(ctx, args), cwd = os.getenv("HOME") },
    },
  })
  return { block_id = result.block_ids and result.block_ids[1] }
end

function M.close(ctx)
  local _, popups = survey(ctx)
  for _, p in ipairs(popups) do close_block(ctx, p.block_id) end
  return { closed = #popups > 0 }
end

-- Close the popup when it's open in this window, else open it here. A popup
-- left open in another tab is closed rather than toggled, so the key always
-- does something you can see.
function M.toggle(ctx, args)
  if not ctx.session_id then fail("no session to open it in: run it from one") end
  local here, popups = survey(ctx)
  -- Without a focused block there's no telling which tab is in front: any
  -- popup counts as shown.
  local shown = here == nil and #popups > 0
  for _, p in ipairs(popups) do
    if p.window_id == here then shown = true end
    close_block(ctx, p.block_id)
  end
  if shown then return { closed = true } end
  return M.open(ctx, args, here)
end

function M.setup(opts)
  for k, v in pairs(opts or {}) do
    if M.options[k] == nil and k ~= "key" and k ~= "go_key" and k ~= "reply_key" then
      rex.log("warn", "rex-recap: ignoring unknown option " .. tostring(k))
    else
      M.options[k] = v
    end
  end

  local function action(name, title, description, run)
    rex.action{
      name = name, title = title, description = description, category = "Recap",
      keywords = "recap agents claude codex status summary", run = run,
    }
  end

  action("recap_toggle", "Recap: Toggle",
    "Your coding agents and where each one got to: open the list, or close it.",
    function(ctx) return M.toggle(ctx) end)
  action("recap_demo", "Recap: Demo",
    "The list on made-up agents: try it, or take screenshots without showing real work.",
    function(ctx) return M.toggle(ctx, { demo = true }) end)

  rex.action{
    name = "recap_items", title = "Recap: List Agents (for other hosts)",
    description = "This server's agents, for rex-recap on another host to list with its own.",
    category = "Recap", args = { waiting = "boolean?" },
    run = function(ctx, args) return M.items(ctx, args) end,
  }
  action("recap_go", "Recap: Go to Agent…",
    "Pick an agent, yours to answer first, and go to it.",
    function(ctx) return M.go(ctx) end)
  action("recap_reply", "Recap: Reply to Agent…",
    "Pick an agent that's waiting on you and send it a reply, without leaving where you are.",
    function(ctx) return M.reply(ctx) end)

  local keys = M.options.key
  if type(keys) == "string" then keys = { keys } end
  for _, k in ipairs(keys or {}) do
    -- true: the key is taken, so it doesn't also reach the terminal.
    rex.bind(k, function(ctx) M.toggle(ctx); return true end)
  end
  if M.options.go_key then
    rex.bind(M.options.go_key, "recap_go")
  end
  if M.options.reply_key then
    rex.bind(M.options.reply_key, "recap_reply")
  end
  return M
end

return M
