import fs from 'node:fs'
import fsp from 'node:fs/promises'
import path from 'node:path'

const NICKNAME_MIN = 2
const NICKNAME_MAX = 12
const NICKNAME_REGEX = /^[\u4e00-\u9fa5A-Za-z0-9_-]+$/
const SCOPES = ['total', 'easy', 'medium', 'hard']

export function normalizeNickname(raw) {
  return String(raw || '').trim()
}

export function normalizeKey(raw) {
  return normalizeNickname(raw).toLowerCase()
}

export function validateNickname(raw) {
  const nick = normalizeNickname(raw)
  if (nick.length < NICKNAME_MIN || nick.length > NICKNAME_MAX) {
    return {
      ok: false,
      code: 'INVALID_NICKNAME_LENGTH',
      message: `昵称长度需在 ${NICKNAME_MIN}-${NICKNAME_MAX} 个字符之间`
    }
  }
  if (!NICKNAME_REGEX.test(nick)) {
    return {
      ok: false,
      code: 'INVALID_NICKNAME_CHARS',
      message: '昵称仅支持中文、字母、数字、下划线和连字符'
    }
  }
  return { ok: true, nickname: nick }
}

export function calculateScore(difficulty, timeSeconds) {
  const baseMap = { easy: 100, medium: 250, hard: 500 }
  const parTimeMap = { easy: 60, medium: 150, hard: 260 }
  const diff = baseMap[difficulty] ? difficulty : 'easy'
  const sec = Math.max(1, Math.min(3600, Math.floor(Number(timeSeconds) || 60)))
  const factor = diff === 'hard' ? 3 : diff === 'medium' ? 2 : 1.5
  const speedBonus = Math.max(0, Math.round((parTimeMap[diff] - sec) * factor))
  return baseMap[diff] + speedBonus
}

function comparePlayers(scope, a, b) {
  if (scope === 'total') {
    if (b.totalScore !== a.totalScore) return b.totalScore - a.totalScore
    return b.wins - a.wins
  }
  const bs = b.bestScores[scope] || 0
  const as = a.bestScores[scope] || 0
  if (bs !== as) return bs - as
  return (a.bestTimes[scope] || 999999) - (b.bestTimes[scope] || 999999)
}

function isEligible(scope, p) {
  if (!p || !p.nickname) return false
  return scope === 'total' ? p.totalScore > 0 : (p.bestScores[scope] || 0) > 0
}

/**
 * 极致性能内存排行榜引擎：
 * 1. Map 索引 + 分维度增量有序数组（二分查找插入 + 局部区间 rankMap 更新，避免每次全量 O(N log N) 排序）
 * 2. 预序列化 Top30 JSON Buffer 缓存（读路径 O(1) 零拷贝）
 * 3. 防抖异步原子落盘（写路径零同步磁盘阻塞）
 */
export class LeaderboardStore {
  constructor(dataFile, options = {}) {
    this.dataFile = dataFile
    this.flushIntervalMs = options.flushIntervalMs ?? 800
    this.players = new Map()
    this.nickIndex = new Map()

    this._cache = {}
    for (const s of SCOPES) {
      this._cache[s] = {
        initialized: false,
        sorted: [],
        rankMap: new Map(), // deviceId -> 1-based rank
        top30Dirty: true,
        top30Items: [],
        top30JsonNoMe: null
      }
    }

    this._dirtyDisk = false
    this._flushTimer = null
    this._flushing = false
    this._loadSync()
  }

  _loadSync() {
    if (!this.dataFile) return
    try {
      if (fs.existsSync(this.dataFile)) {
        const raw = fs.readFileSync(this.dataFile, 'utf8')
        const parsed = JSON.parse(raw)
        if (parsed && typeof parsed === 'object') {
          const pObj = parsed.players || {}
          for (const k of Object.keys(pObj)) {
            this.players.set(k, pObj[k])
          }
          const nObj = parsed.nickIndex || {}
          for (const k of Object.keys(nObj)) {
            this.nickIndex.set(k, nObj[k])
          }
        }
      }
    } catch (e) {
      console.error('[store] load failed, starting fresh:', e.message)
    }
  }

  _scheduleFlush() {
    if (!this.dataFile) return
    this._dirtyDisk = true
    if (this._flushTimer || this._flushing) return
    this._flushTimer = setTimeout(() => {
      this._flushTimer = null
      this.flushNow().catch((err) => {
        console.error('[store] async flush error:', err.message)
      })
    }, this.flushIntervalMs)
    if (typeof this._flushTimer.unref === 'function') {
      this._flushTimer.unref()
    }
  }

  async flushNow() {
    if (!this.dataFile || !this._dirtyDisk || this._flushing) return
    this._flushing = true
    this._dirtyDisk = false
    try {
      const dir = path.dirname(this.dataFile)
      await fsp.mkdir(dir, { recursive: true })
      const snapshot = JSON.stringify({
        players: Object.fromEntries(this.players),
        nickIndex: Object.fromEntries(this.nickIndex)
      })
      const tmp = `${this.dataFile}.tmp`
      await fsp.writeFile(tmp, snapshot, 'utf8')
      await fsp.rename(tmp, this.dataFile)
    } finally {
      this._flushing = false
      if (this._dirtyDisk) {
        this._scheduleFlush()
      }
    }
  }

  flushSync() {
    if (!this.dataFile || !this._dirtyDisk) return
    this._dirtyDisk = false
    const dir = path.dirname(this.dataFile)
    if (!fs.existsSync(dir)) {
      fs.mkdirSync(dir, { recursive: true })
    }
    const snapshot = JSON.stringify({
      players: Object.fromEntries(this.players),
      nickIndex: Object.fromEntries(this.nickIndex)
    })
    const tmp = `${this.dataFile}.tmp`
    fs.writeFileSync(tmp, snapshot, 'utf8')
    fs.renameSync(tmp, this.dataFile)
  }

  _ensureScopeInitialized(scope) {
    const validScope = this._cache[scope] ? scope : 'total'
    const cache = this._cache[validScope]
    if (cache.initialized) return cache

    const list = []
    for (const p of this.players.values()) {
      if (isEligible(validScope, p)) list.push(p)
    }
    list.sort((a, b) => comparePlayers(validScope, a, b))

    const rankMap = new Map()
    for (let i = 0; i < list.length; i++) {
      rankMap.set(list[i].deviceId, i + 1)
    }

    cache.sorted = list
    cache.rankMap = rankMap
    cache.initialized = true
    cache.top30Dirty = true
    cache.top30JsonNoMe = null
    return cache
  }

  /**
   * 增量维护有序数组：仅移动单个玩家并更新受影响区间的 rankMap（替代全量 O(N log N) 排序）
   */
  _upsertIntoScope(scope, player) {
    const cache = this._cache[scope]
    if (!cache || !cache.initialized) return

    const eligible = isEligible(scope, player)
    const oldRank = cache.rankMap.get(player.deviceId) || 0
    const sorted = cache.sorted

    if (!eligible) {
      if (oldRank > 0) {
        const oldIdx = oldRank - 1
        sorted.splice(oldIdx, 1)
        cache.rankMap.delete(player.deviceId)
        for (let i = oldIdx; i < sorted.length; i++) {
          cache.rankMap.set(sorted[i].deviceId, i + 1)
        }
        if (oldIdx < 30) {
          cache.top30Dirty = true
          cache.top30JsonNoMe = null
        }
      }
      return
    }

    let oldIdx = -1
    if (oldRank > 0) {
      oldIdx = oldRank - 1
      sorted.splice(oldIdx, 1)
    }

    // 二分查找目标插入位置
    let lo = 0
    let hi = sorted.length
    while (lo < hi) {
      const mid = (lo + hi) >>> 1
      if (comparePlayers(scope, player, sorted[mid]) < 0) {
        hi = mid
      } else {
        lo = mid + 1
      }
    }
    const newIdx = lo
    sorted.splice(newIdx, 0, player)

    // 仅刷新发生位移的区间 [start, end]
    const start = oldIdx === -1 ? newIdx : Math.min(oldIdx, newIdx)
    const end = oldIdx === -1 ? sorted.length - 1 : Math.max(oldIdx, newIdx)
    for (let i = start; i <= end; i++) {
      cache.rankMap.set(sorted[i].deviceId, i + 1)
    }

    if (newIdx < 30 || (oldIdx !== -1 && oldIdx < 30)) {
      cache.top30Dirty = true
      cache.top30JsonNoMe = null
    }
  }

  _ensureTop30Cache(scope) {
    const cache = this._ensureScopeInitialized(scope)
    if (!cache.top30Dirty && cache.top30JsonNoMe) return cache

    const top30 = cache.sorted.slice(0, 30).map((p, idx) => ({
      rank: idx + 1,
      deviceId: p.deviceId,
      nickname: p.nickname,
      deviceModel: p.deviceModel,
      score: scope === 'total' ? p.totalScore : p.bestScores[scope] || 0,
      bestTime: scope === 'total' ? 0 : p.bestTimes[scope] || 0,
      wins: p.wins
    }))

    cache.top30Items = top30
    cache.top30JsonNoMe = Buffer.from(
      JSON.stringify({
        ok: true,
        scope,
        totalPlayers: cache.sorted.length,
        items: top30,
        me: null
      })
    )
    cache.top30Dirty = false
    return cache
  }

  _ensurePlayer(deviceId, deviceModel = '') {
    const id = String(deviceId || '').trim()
    if (!id) return null
    let player = this.players.get(id)
    if (!player) {
      player = {
        deviceId: id,
        nickname: '',
        deviceModel: deviceModel || 'Xiaomi Band 10',
        totalScore: 0,
        wins: 0,
        bestScores: { easy: 0, medium: 0, hard: 0 },
        bestTimes: { easy: 0, medium: 0, hard: 0 },
        updatedAt: Date.now()
      }
      this.players.set(id, player)
    } else if (deviceModel) {
      player.deviceModel = deviceModel
    }
    return player
  }

  getRankForDevice(deviceId, scope = 'total') {
    const cache = this._ensureScopeInitialized(scope)
    return cache.rankMap.get(deviceId) || 0
  }

  getPlayer(deviceId) {
    const id = String(deviceId || '').trim()
    const player = this.players.get(id) || null
    const rank = player ? this.getRankForDevice(id, 'total') : 0
    return { player, rank }
  }

  setNickname(deviceId, rawNickname, deviceModel = '') {
    const id = String(deviceId || '').trim()
    if (!id || id.length < 4 || id.length > 128) {
      return { ok: false, status: 400, code: 'INVALID_DEVICE_ID', message: '无效的设备唯一标识' }
    }

    const check = validateNickname(rawNickname)
    if (!check.ok) {
      return { ok: false, status: 400, code: check.code, message: check.message }
    }

    const nextNick = check.nickname
    const nextKey = normalizeKey(nextNick)
    const ownerId = this.nickIndex.get(nextKey)

    if (ownerId && ownerId !== id) {
      return {
        ok: false,
        status: 409,
        code: 'NICKNAME_TAKEN',
        message: '该昵称已被占用，请更换其他昵称'
      }
    }

    const player = this._ensurePlayer(id, deviceModel)
    const hadNickname = Boolean(player.nickname)
    const prevKey = hadNickname ? normalizeKey(player.nickname) : ''
    if (prevKey && prevKey !== nextKey && this.nickIndex.get(prevKey) === id) {
      this.nickIndex.delete(prevKey)
    }

    player.nickname = nextNick
    player.updatedAt = Date.now()
    this.nickIndex.set(nextKey, id)

    for (let i = 0; i < SCOPES.length; i++) {
      const s = SCOPES[i]
      const c = this._cache[s]
      if (!c.initialized) continue
      if (!hadNickname) {
        this._upsertIntoScope(s, player)
      } else {
        const r = c.rankMap.get(id) || 0
        if (r > 0 && r <= 30) {
          c.top30Dirty = true
          c.top30JsonNoMe = null
        }
      }
    }
    this._scheduleFlush()

    return {
      ok: true,
      status: 200,
      player,
      rank: this.getRankForDevice(id, 'total')
    }
  }

  submitScore({ deviceId, difficulty, timeSeconds, deviceModel = '' }) {
    const id = String(deviceId || '').trim()
    if (!id || id.length < 4) {
      return { ok: false, status: 400, code: 'INVALID_DEVICE_ID', message: '无效的设备唯一标识' }
    }
    if (!['easy', 'medium', 'hard'].includes(difficulty)) {
      return { ok: false, status: 400, code: 'INVALID_DIFFICULTY', message: '无效的难度参数' }
    }

    const player = this._ensurePlayer(id, deviceModel)
    const sec = Math.max(1, Math.min(3600, Math.floor(Number(timeSeconds) || 60)))
    const earned = calculateScore(difficulty, sec)

    player.totalScore += earned
    player.wins += 1
    let diffChanged = false
    if (earned > (player.bestScores[difficulty] || 0)) {
      player.bestScores[difficulty] = earned
      diffChanged = true
    }
    if (!player.bestTimes[difficulty] || sec < player.bestTimes[difficulty]) {
      player.bestTimes[difficulty] = sec
      diffChanged = true
    }
    player.updatedAt = Date.now()

    this._upsertIntoScope('total', player)
    if (diffChanged) {
      this._upsertIntoScope(difficulty, player)
    }
    this._scheduleFlush()

    return {
      ok: true,
      status: 200,
      earnedScore: earned,
      player,
      rank: this.getRankForDevice(id, 'total'),
      diffRank: this.getRankForDevice(id, difficulty)
    }
  }

  getLeaderboardBuffer({ scope = 'total', deviceId = '', limit = 30 } = {}) {
    const validScope = this._cache[scope] ? scope : 'total'
    const cache = this._ensureTop30Cache(validScope)
    const capped = Math.max(1, Math.min(100, Number(limit) || 30))

    if (!deviceId && capped === 30 && cache.top30JsonNoMe) {
      return cache.top30JsonNoMe
    }

    const items =
      capped === 30
        ? cache.top30Items
        : cache.sorted.slice(0, capped).map((p, idx) => ({
            rank: idx + 1,
            deviceId: p.deviceId,
            nickname: p.nickname,
            deviceModel: p.deviceModel,
            score: validScope === 'total' ? p.totalScore : p.bestScores[validScope] || 0,
            bestTime: validScope === 'total' ? 0 : p.bestTimes[validScope] || 0,
            wins: p.wins
          }))

    const myPlayer = deviceId ? this.players.get(deviceId) || null : null
    const myRank = deviceId ? cache.rankMap.get(deviceId) || 0 : 0

    return Buffer.from(
      JSON.stringify({
        ok: true,
        scope: validScope,
        totalPlayers: cache.sorted.length,
        items,
        me: myPlayer
          ? {
              rank: myRank,
              deviceId: myPlayer.deviceId,
              nickname: myPlayer.nickname,
              score:
                validScope === 'total'
                  ? myPlayer.totalScore
                  : myPlayer.bestScores[validScope] || 0,
              bestTime:
                validScope === 'total' ? 0 : myPlayer.bestTimes[validScope] || 0,
              wins: myPlayer.wins
            }
          : null
      })
    )
  }

  getLeaderboard(opts = {}) {
    return JSON.parse(this.getLeaderboardBuffer(opts).toString('utf8'))
  }
}
