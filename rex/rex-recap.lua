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
--   key     a key for Recap: Toggle (default none: use the command palette)
--   bounds  { x, y, w, h } of the floating pane, as fractions of the window
--           (default { 0.1, 0.08, 0.8, 0.8 })

local M = {}

M.options = {
  bin = "rex-recap",
  key = nil,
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
    if M.options[k] == nil and k ~= "key" then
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

  if M.options.key then
    rex.bind(M.options.key, "recap_toggle")
  end
  return M
end

return M
