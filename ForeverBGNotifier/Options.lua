local ADDON, ns = ...

-- Settings panel (Esc -> Options -> AddOns -> Forever BG Notifier).
-- Uses the modern Settings vertical-layout API; every control mirrors
-- a /fbgn command through the shared ns.* functions in Core.lua.
--
-- IMPORTANT: only proper initializer objects may be passed to
-- layout:AddInitializer (section headers and buttons via their
-- CreateSettings*Initializer constructors). A raw Lua function there
-- breaks element creation for the whole page on the real client
-- (blank panel with the previous page bleeding through).

local Options = {}
ns.Options = Options

local category

local VarType = (Settings and Settings.VarType) or { Boolean = "boolean" }

local function Header(layout, title)
  if CreateSettingsListSectionHeaderInitializer then
    layout:AddInitializer(CreateSettingsListSectionHeaderInitializer(title))
  end
end

local function Proxy(variable, name, default, get, set)
  return Settings.RegisterProxySetting(
    category, "FOREVERBGNOTIFIER_" .. variable, VarType.Boolean, name, default, get, set)
end

local function Checkbox(variable, name, default, get, set, description)
  Settings.CreateCheckbox(category, Proxy(variable, name, default, get, set), description)
end

local function AddButton(layout, name, label, onClick, description)
  if CreateSettingsButtonInitializer then
    layout:AddInitializer(CreateSettingsButtonInitializer(name, label, onClick, description, true))
  end
end

function Options.Register()
  if category then return end
  if not (Settings and Settings.RegisterVerticalLayoutCategory
      and Settings.RegisterProxySetting and Settings.CreateCheckbox) then
    return
  end
  local layout
  category, layout = Settings.RegisterVerticalLayoutCategory("Forever BG Notifier")
  Header(layout, "Forever BG Notifier")
  Checkbox("enabled", "Enable battleground queue notifications", true,
    function() return ns.GetEnabled() end,
    function(v) ns.SetEnabled(v) end,
    "Battleground queue pops ping Discord via the companion app (must be running on this PC). Same as /fbgn on.")
  Checkbox("debug", "Debug logging", false,
    function() return ns.GetDebug() end,
    function(v) ns.SetDebug(v) end,
    "Log every queue-slot transition to chat. Same as /fbgn debug.")
  Header(layout, "Test & status")
  AddButton(layout, "Test ping", "Send test ping",
    function() ns.SendTest() end,
    "Sends a test signal screenshot; the companion should post to Discord within a few seconds. Same as /fbgn test.")
  AddButton(layout, "Status", "Print status to chat",
    function() ns.PrintStatus() end,
    "Prints enabled state, queued signals, last screenshot result and queue slots. Same as /fbgn status.")
  Settings.RegisterAddOnCategory(category)
end

function Options.Open()
  if not category then
    Options.Register()
  end
  if not category then
    print("|cff33ff99ForeverBGNotifier:|r settings page isn't available on this client; use the /fbgn commands")
    return
  end
  Settings.OpenToCategory(category:GetID())
end
