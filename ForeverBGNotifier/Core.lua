local ADDON, ns = ...

-- Forever BG Notifier
-- Detects "confirm" (queue popped) for battlegrounds and signals the
-- companion app by taking a screenshot with a small black/white strip
-- encoded in the top rows. The companion reads the strip, posts to a
-- Discord webhook (@mentioning you) and deletes the screenshot.
--
-- Addons cannot reach the network, so the screenshot is the only
-- realtime channel out of the game. The strip layout (4px blocks,
-- sync + header + payload + CRCs) follows the approach proven by the
-- DOINK addon for WoW Forever (MIT); this file's contract is its own
-- (version 1, own sync use) and is mirrored by the companion's codec.go.
--
-- Grid geometry is re-derived from the current window size on every
-- signal: moving the WoW window between monitors (e.g. 4K -> 1440p)
-- changes the screenshot's pixel size, and a grid built for the old
-- size renders at the wrong scale and becomes unreadable.

local DB
local charDBGlobal = "ForeverBGNotifierCharDB"

local SYNC = "1010101010110011"
local VERSION = 1
local MIN_COLS, MAX_COLS = 256, 1200
local MAX_ROWS = 32
local MAX_PAYLOAD = 512
local SPACING = 1.1 -- seconds between shots (filenames have 1s resolution)
local TIMEOUT = 3
local TRIES = 2
local QUEUE_MAX = 8

local band, bxor, lshift, rshift = bit.band, bit.bxor, bit.lshift, bit.rshift

local function Print(fmt, ...)
  print("|cff33ff99ForeverBGNotifier:|r " .. string.format(fmt or "", ...))
end

local function Debug(fmt, ...)
  if DB and DB.debug then Print(fmt, ...) end
end

------------------------------------------------------------------ encoding

local function crc16(bytes)
  local crc = 0xFFFF
  for i = 1, #bytes do
    crc = bxor(crc, lshift(bytes:byte(i), 8))
    for _ = 1, 8 do
      if band(crc, 0x8000) ~= 0 then
        crc = bxor(lshift(crc, 1), 0x1021)
      else
        crc = lshift(crc, 1)
      end
      crc = band(crc, 0xFFFF)
    end
  end
  return crc
end

local function crc8(bytes)
  local crc = 0
  for i = 1, #bytes do
    crc = bxor(crc, bytes:byte(i))
    for _ = 1, 8 do
      if band(crc, 0x80) ~= 0 then
        crc = band(bxor(lshift(crc, 1), 0x07), 0xFF)
      else
        crc = band(lshift(crc, 1), 0xFF)
      end
    end
  end
  return crc
end

local function AppendBits(bits, value, count)
  for i = count - 1, 0, -1 do
    bits[#bits + 1] = band(rshift(value, i), 1)
  end
end

-- Rows of 0/1 as wide as the screen: row 0 = sync + header, then payload.
-- Header (9 bytes): version(4) flags(4), cols(16), dataRows(8),
-- payloadLen(16), payloadCRC16(16), headerCRC8(8).
local function Encode(payload, cols)
  if #payload > MAX_PAYLOAD then return nil end
  local dataRows = math.max(1, math.ceil(#payload * 8 / cols))
  local pc = crc16(payload)
  local header = string.char(
    lshift(VERSION, 4),
    band(rshift(cols, 8), 0xFF), band(cols, 0xFF),
    dataRows,
    band(rshift(#payload, 8), 0xFF), band(#payload, 0xFF),
    band(rshift(pc, 8), 0xFF), band(pc, 0xFF))
  local row0 = {}
  for i = 1, #SYNC do row0[i] = tonumber(SYNC:sub(i, i)) end
  for i = 1, #header do AppendBits(row0, header:byte(i), 8) end
  AppendBits(row0, crc8(header), 8)
  for c = #row0 + 1, cols do row0[c] = 0 end
  local data = {}
  for i = 1, #payload do AppendBits(data, payload:byte(i), 8) end
  local rows = { row0 }
  for r = 1, dataRows do
    local row, offset = {}, (r - 1) * cols
    for c = 1, cols do row[c] = data[offset + c] or 0 end
    rows[r + 1] = row
  end
  return rows
end

local function JsonEscape(s)
  s = tostring(s)
  s = s:gsub('[\\"%z\1-\31]', function(c)
    if c == '"' then return '\\"' end
    if c == '\\' then return '\\\\' end
    if c == '\n' then return '\\n' end
    if c == '\r' then return '\\r' end
    if c == '\t' then return '\\t' end
    return string.format('\\u%04x', c:byte())
  end)
  return '"' .. s .. '"'
end

local function JsonEncode(tbl)
  local parts = {}
  for k, v in pairs(tbl) do
    local value
    if type(v) == "number" then
      value = tostring(v)
    elseif type(v) == "boolean" then
      value = v and "true" or "false"
    elseif type(v) == "string" then
      value = JsonEscape(v)
    end
    if value then parts[#parts + 1] = JsonEscape(k) .. ":" .. value end
  end
  return "{" .. table.concat(parts, ",") .. "}"
end

------------------------------------------------------------------ cvars

local function GetCV(name)
  if C_CVar and C_CVar.GetCVar then return C_CVar.GetCVar(name) end
  if GetCVar then return GetCVar(name) end
  return nil
end

local function SetCV(name, value)
  if C_CVar and C_CVar.SetCVar then return C_CVar.SetCVar(name, value) end
  if SetCVar then return SetCVar(name, value) end
end

local function SwapFormat()
  if not DB then return end
  local restore = DB.restore
  local format = GetCV("screenshotFormat")
  if format and format:lower() ~= "tga" then
    restore = restore or {}
    restore.format = format
    SetCV("screenshotFormat", "tga")
    DB.restore = restore
  end
end

local function RestoreFormat()
  if not DB or not DB.restore then return end
  if DB.restore.format then SetCV("screenshotFormat", DB.restore.format) end
  DB.restore = nil
end

------------------------------------------------------------------ grid

local grid, textures, backing
local B, COLS
local queue = {}
local state = "idle" -- idle | shooting
local shotAt = 0
local lastShotTime = -math.huge
local lastResult

-- Screenshot pixel size = client-area size, i.e. UIParent's size in
-- pixels (units * effective scale). Deliberately NOT
-- GetPhysicalScreenSize(): when the window is on a smaller monitor or
-- resized, the physical screen size no longer matches the screenshot.
local function ClientPixelSize()
  local scale = (UIParent and UIParent:GetEffectiveScale()) or 1
  local w = UIParent and UIParent:GetWidth() or 0
  local h = UIParent and UIParent:GetHeight() or 0
  w = math.floor(w * scale + 0.5)
  h = math.floor(h * scale + 0.5)
  if w < 640 or h < 480 then
    if type(GetPhysicalScreenSize) == "function" then
      local ok, pw, ph = pcall(GetPhysicalScreenSize)
      if ok and pw and ph then return pw, ph, scale end
    end
    return 1920, 1080, scale
  end
  return w, h, scale
end

local gridSig = nil

local function TeardownGrid()
  if grid then
    grid:Hide()
    if grid.SetParent then grid:SetParent(nil) end
  end
  grid, backing = nil, nil
  textures = {}
  gridSig = nil
end

-- (Re)build the grid if the window size changed since the last build
-- (monitor switch, resize, fullscreen toggle). Called on every signal.
local function EnsureGrid()
  local clientW, clientH, scale = ClientPixelSize()
  local sig = string.format("%dx%d@%.3f", clientW, clientH, scale)
  if grid and gridSig == sig then return end
  TeardownGrid()
  B = 4
  COLS = math.max(MIN_COLS, math.min(MAX_COLS, math.floor(clientW / B) - 1))
  grid = CreateFrame("Frame", nil, UIParent)
  grid:SetFrameStrata("TOOLTIP")
  grid:SetFrameLevel(10000)
  grid:EnableMouse(false)
  if grid.SetIgnoreParentScale then
    grid:SetIgnoreParentScale(true)
    grid:SetScale(768 / clientH)
  else
    grid:SetScale(768 / clientH / scale)
  end
  grid:SetPoint("TOPLEFT", UIParent, "TOPLEFT", 0, 0)
  grid:SetSize((COLS + 1) * B, (MAX_ROWS + 2) * B)
  backing = grid:CreateTexture(nil, "BACKGROUND")
  backing:SetPoint("TOPLEFT", grid, "TOPLEFT", 0, 0)
  backing:SetColorTexture(0, 0, 0, 1)
  textures = {}
  gridSig = sig
  grid:Hide()
end

local function RowTextures(r, need)
  local line = textures[r]
  if not line then
    line = {}
    textures[r] = line
  end
  while #line < need do
    local c = #line + 1
    local t = grid:CreateTexture(nil, "ARTWORK")
    t:SetSize(B, B)
    t:SetPoint("TOPLEFT", grid, "TOPLEFT", (c - 1) * B, -(r - 1) * B)
    line[c] = t
  end
  return line
end

local function Paint(rows)
  backing:SetSize((COLS + 1) * B, (#rows + 1) * B)
  for r = 1, math.max(#rows, #textures) do
    local row = rows[r]
    local need = 0
    if row then
      for c = #row, 1, -1 do
        if row[c] == 1 then need = c break end
      end
    end
    local line = textures[r]
    if line then
      for c = 1, #line do
        local t = line[c]
        if row and c <= need then
          local v = row[c]
          t:SetColorTexture(v, v, v, 1)
          t:Show()
        else
          t:Hide()
        end
      end
    end
    if row and need > 0 then
      local created = RowTextures(r, need)
      for c = 1, need do
        local v = row[c]
        created[c]:SetColorTexture(v, v, v, 1)
        created[c]:Show()
      end
    end
  end
end

local function Finish(result)
  if grid then grid:Hide() end
  RestoreFormat()
  lastShotTime = GetTime()
  lastResult = result
  state = "idle"
end

local function ClearQueue()
  queue = {}
  if grid then grid:Hide() end
  if state ~= "idle" then RestoreFormat() end
  state = "idle"
end

local driver
local function OnUpdate()
  if state == "idle" then
    if #queue == 0 or GetTime() < lastShotTime + SPACING then return end
    if not UIParent:IsVisible() then return end -- Alt-Z hides the grid too
    Paint(queue[1].rows)
    grid:Show()
    SwapFormat()
    shotAt = GetTime()
    state = "shooting"
    Screenshot()
  elseif state == "shooting" then
    if grid:IsShown() then
      grid:Hide() -- the captured frame has been drawn; hide one frame later
    elseif GetTime() - shotAt > TIMEOUT then
      Debug("screenshot: no answer from the client in %ds; moving on", TIMEOUT)
      table.remove(queue, 1)
      Finish("failed")
    end
  end
end

local function OnDriverEvent(_, event, ...)
  if event == "ADDON_ACTION_BLOCKED" or event == "ADDON_ACTION_FORBIDDEN" then
    local who, func = ...
    if who ~= ADDON then return end
    if not tostring(func or ""):find("Screenshot", 1, true) then return end
    if DB then DB.enabled = false end
    ClearQueue()
    lastResult = "blocked"
    Print("screenshots are blocked by this client; notifications disabled. Use /fbgn debug for details.")
    return
  end
  if state ~= "shooting" then return end
  if event == "SCREENSHOT_SUCCEEDED" then
    table.remove(queue, 1)
    Finish("ok")
  elseif event == "SCREENSHOT_FAILED" then
    queue[1].tries = queue[1].tries + 1
    Debug("screenshot failed (try %d of %d)", queue[1].tries, TRIES)
    if queue[1].tries >= TRIES then table.remove(queue, 1) end
    Finish("failed")
  end
end

local function StartDriver()
  EnsureGrid()
  if not driver then
    driver = CreateFrame("Frame")
    driver:SetScript("OnEvent", OnDriverEvent)
    for _, e in ipairs({
      "SCREENSHOT_SUCCEEDED", "SCREENSHOT_FAILED",
      "ADDON_ACTION_BLOCKED", "ADDON_ACTION_FORBIDDEN",
    }) do
      pcall(driver.RegisterEvent, driver, e)
    end
  end
  driver:SetScript("OnUpdate", OnUpdate)
  driver:Show()
end

local function SendSignal(payload)
  local json = JsonEncode(payload)
  if #json > MAX_PAYLOAD then
    Print("payload too long (%d bytes); not sending", #json)
    return false
  end
  StartDriver()
  local ok, rows = pcall(Encode, json, COLS)
  if not rows then
    Print("could not encode signal; not sending")
    return false
  end
  if #queue >= QUEUE_MAX then
    table.remove(queue, state == "idle" and 1 or 2)
  end
  queue[#queue + 1] = { rows = rows, tries = 0 }
  return true
end

------------------------------------------------------------------ detection

local slots = {} -- [index] = { status=, name=, since= }

local function SafeStatus(i)
  local a, b, c, d, e, f
  local ok, r1, r2, r3, r4, r5, r6
  if type(GetBattlefieldStatus) == "function" then
    ok, r1, r2, r3, r4, r5, r6 = pcall(GetBattlefieldStatus, i)
  elseif C_PvP and type(C_PvP.GetBattlefieldStatus) == "function" then
    ok, r1, r2, r3, r4, r5, r6 = pcall(C_PvP.GetBattlefieldStatus, i)
  else
    return nil
  end
  if not ok then
    Debug("GetBattlefieldStatus(%d) errored: %s", i, tostring(r1))
    return nil
  end
  if type(r1) == "table" then
    return r1.status, r1.mapName or r1.name, r1.teamSize, r1.registeredMatch,
      r1.suspendedQueue, r1.queueType, r1.gameType
  end
  return r1, r2, r3, r4, r5, r6
end

local function MaxSlots()
  local n
  if type(GetMaxBattlefieldID) == "function" then
    local ok, v = pcall(GetMaxBattlefieldID)
    if ok then n = v end
  end
  n = tonumber(n) or 3
  if n < 1 then n = 1 end
  if n > 5 then n = 5 end
  return n
end

local function SafeNumber(fn, i)
  if type(fn) ~= "function" then return nil end
  local ok, v = pcall(fn, i)
  if not ok then return nil end
  return tonumber(v)
end

local function CharName()
  local name, surname = UnitName("player")
  if surname and surname ~= "" and name then
    return name .. " " .. surname
  end
  return name or "Unknown"
end

-- Discord configuration (webhook URL, user ID to mention) lives only
-- in the companion's config.json. The addon never stores it: keeping
-- the webhook secret out of the SavedVariables under WTF means one
-- place to rotate it, and the addon has no business holding secrets.
local function FirePop(index, info)
  local waited = SafeNumber(GetBattlefieldTimeWaited, index)
  if (not waited or waited <= 0) and info.since then
    -- NB: 0 is truthy in Lua; Forever's GetBattlefieldTimeWaited can
    -- return 0 at confirm time, so test <= 0 explicitly.
    waited = math.floor(GetTime() - info.since)
  end
  local expires = SafeNumber(GetBattlefieldPortExpiration, index)
  local payload = {
    v = VERSION,
    type = "pop",
    map = info.map,
    char = CharName(),
    waited = waited,
    expires = expires,
    queueType = info.queueType,
  }
  Print("Battleground queue popped: %s (companion will ping Discord)", info.map)
  if PlaySoundFile then
    pcall(PlaySoundFile, "Interface\\AddOns\\ForeverBGNotifier\\Media\\alert.wav", "Master")
  end
  if not SendSignal(payload) then
    Print("could not signal the companion; check /fbgn status")
  end
end

local function CheckSlot(i)
  local status, mapName, teamSize, _registered, _suspended, queueType, gameType =
    SafeStatus(i)
  if not status then return end
  status = tostring(status):lower()
  local slot = slots[i] or {}
  slots[i] = slot
  local prev = slot.status
  Debug("slot %d: %s -> %s map=%s queueType=%s teamSize=%s",
    i, tostring(prev), status, tostring(mapName), tostring(queueType), tostring(teamSize))
  if status == "queued" then
    if mapName and mapName ~= "" then slot.name = mapName end
    if not slot.since then slot.since = GetTime() end
  elseif status == "confirm" then
    -- Forever queues are battlegrounds only (there are no arena or
    -- skirmish queues to filter out): a confirm transition is a pop.
    if prev ~= "confirm" and DB and DB.enabled then
      FirePop(i, {
        map = slot.name or mapName or gameType or "Battleground",
        since = slot.since,
        queueType = queueType,
      })
    end
  elseif status == "active" or status == "none" or status == "error" then
    slot.name = nil
    slot.since = nil
  end
  slot.status = status
end

------------------------------------------------------------------ commands

-- Shared controls: slash commands and the Settings panel (Options.lua)
-- both go through these so they can never disagree.
local function SetEnabled(on)
  if DB then DB.enabled = on and true or false end
end

local function SetDebug(on)
  if DB then DB.debug = on and true or false end
end

local function SendTest()
  local sent = SendSignal({
    v = VERSION, type = "test", map = "Warsong Gulch", char = CharName(),
  })
  Print(sent and "test signal sent; companion should post to Discord within a few seconds"
    or "test signal could not be sent (see /fbgn status)")
  return sent
end

local function StatusLines()
  local lines = {}
  if not DB then
    lines[1] = "still loading..."
    return lines
  end
  lines[#lines + 1] = string.format("enabled=%s debug=%s queuedSignals=%d lastShot=%s",
    tostring(DB.enabled), tostring(DB.debug), #queue, tostring(lastResult or "none"))
  for i = 1, MaxSlots() do
    local s = slots[i]
    if s and s.status then
      lines[#lines + 1] = string.format("  slot %d: %s %s", i, s.status, s.name or "")
    end
  end
  return lines
end

local function PrintStatus()
  for _, line in ipairs(StatusLines()) do Print("%s", line) end
end

ns.SetEnabled = SetEnabled
ns.SetDebug = SetDebug
ns.SendTest = SendTest
ns.PrintStatus = PrintStatus
ns.StatusLines = StatusLines
ns.GetEnabled = function()
  if not DB then return true end -- still loading; on is the default
  return DB.enabled
end
ns.GetDebug = function() return DB and DB.debug or false end

SLASH_FOREVERBGNOTIFIER1 = "/fbgn"
SLASH_FOREVERBGNOTIFIER2 = "/foreverbgnotifier"
SlashCmdList["FOREVERBGNOTIFIER"] = function(msg)
  local raw = tostring(msg or "")
  local cmd = (raw:lower():match("^(%S+)") or "")
  if cmd == "on" then
    SetEnabled(true)
    Print("on — battleground queue pops will ping Discord (companion must be running)")
  elseif cmd == "off" then
    SetEnabled(false)
    Print("off")
  elseif cmd == "test" then
    SendTest()
  elseif cmd == "debug" then
    SetDebug(not (DB and DB.debug))
    Print("debug %s", DB and tostring(DB.debug) or "?")
  elseif cmd == "config" then
    if ns.Options and ns.Options.Open then
      ns.Options.Open()
    else
      Print("settings page isn't available on this client; commands still work")
    end
  elseif cmd == "status" or cmd == "" then
    PrintStatus()
  else
    Print("commands: on | off | test | status | debug | config")
  end
end

------------------------------------------------------------------ init

local frame = CreateFrame("Frame")
frame:RegisterEvent("ADDON_LOADED")
frame:RegisterEvent("UPDATE_BATTLEFIELD_STATUS")
frame:SetScript("OnEvent", function(_, event, arg1)
  if event == "ADDON_LOADED" then
    if arg1 ~= ADDON then return end
    _G[charDBGlobal] = _G[charDBGlobal] or {}
    DB = _G[charDBGlobal]
    if DB.enabled == nil then DB.enabled = true end
    if DB.debug == nil then DB.debug = false end
    if DB.webhookUrl ~= nil or DB.discordUserId ~= nil then
      DB.webhookUrl, DB.discordUserId = nil, nil
      Print("Discord settings are no longer stored in the addon; they live in the companion's config.json now")
    end
    RestoreFormat()
    StartDriver()
    if ns.Options and ns.Options.Register then ns.Options.Register() end
    Print("loaded. /fbgn for commands (companion must be running for Discord pings)")
  elseif event == "UPDATE_BATTLEFIELD_STATUS" then
    if not DB then return end
    local index = tonumber(arg1)
    if index then
      CheckSlot(index)
    else
      for i = 1, MaxSlots() do CheckSlot(i) end
    end
  end
end)

-- Exposed for offline harnesses / debugging.
ns._test = {
  encode = Encode,
  crc16 = crc16,
  crc8 = crc8,
  checkSlot = CheckSlot,
  slots = slots,
  ensureGrid = EnsureGrid,
  cols = function() return COLS end,
  block = function() return B end,
}
