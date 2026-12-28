'use client'

import { useEffect, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent } from 'react'
import LeagueAvatar from '../LeagueAvatar'
import { ChevronLeft, ChevronRight, Pause, Play, RotateCcw } from '../icons'
import { domainLabel } from '../../lib/graphDomains'
import type { WrappedPayload } from '../../lib/wrappedApi'
import type { AvatarFrameTier } from '../../lib/wrappedCardCanvas'
import type { SoundtrackActId } from '../../lib/wrappedSoundtrack'

interface StorySlide {
  id: string
  act: SoundtrackActId
  kicker: string
  hook: string
  heroValue: string
  heroUnit?: string
  detail: string
  subDetail?: string
  caption?: string
  showAvatar?: boolean
  isWelcome?: boolean
  bars?: { label: string; value: string; pct: number }[]
}

interface StoryLook {
  dark: boolean
  bg: string
  ink: string
  sub: string
  muted: string
  accent: string
  accentInk: string
  panel: string
  rule: string
}

// Flat, subject-led palettes from the card themes. No gradients or glow.
const STORY_LOOKS: Record<SoundtrackActId, StoryLook> = {
  curiosity: {
    dark: false,
    bg: '#f7f8fa',
    ink: '#0d1117',
    sub: '#2d3542',
    muted: '#4c5564',
    accent: '#1448c8',
    accentInk: '#ffffff',
    panel: '#e4e8ef',
    rule: '#cfd6e2',
  },
  discovery: {
    dark: true,
    bg: '#0b2444',
    ink: '#f4f8fc',
    sub: '#cfe2f7',
    muted: '#a2c6ea',
    accent: '#f2c138',
    accentInk: '#0b2444',
    panel: '#194378',
    rule: '#2a5488',
  },
  achievement: {
    dark: true,
    bg: '#1239a8',
    ink: '#ffffff',
    sub: '#e2ebff',
    muted: '#c7d9ff',
    accent: '#ffd447',
    accentInk: '#0d1a40',
    panel: '#1e4cc9',
    rule: '#4f74d8',
  },
  intensity: {
    dark: true,
    bg: '#0f1216',
    ink: '#f5f7fa',
    sub: '#c9d3e0',
    muted: '#a7b4c7',
    accent: '#5aa9ff',
    accentInk: '#0b121c',
    panel: '#242c37',
    rule: '#3a4352',
  },
  reflection: {
    dark: false,
    bg: '#f4f8f5',
    ink: '#0d1117',
    sub: '#2d3542',
    muted: '#4c5564',
    accent: '#0d6e4f',
    accentInk: '#ffffff',
    panel: '#dfece4',
    rule: '#c5d8cc',
  },
  optimism: {
    dark: false,
    bg: '#f8faff',
    ink: '#0a0a0c',
    sub: '#2d3542',
    muted: '#4c5564',
    accent: '#1448c8',
    accentInk: '#ffffff',
    panel: '#e4e8ef',
    rule: '#cfd6e2',
  },
}

interface WrappedStoryPlayerProps {
  payload: WrappedPayload
  avatarUrl?: string
  avatarPreset?: number | null
  frameTier: AvatarFrameTier
  onActChange?: (act: SoundtrackActId) => void
  onStartAudio?: () => void
  onFinishToCards: () => void
}

const SLIDE_DURATION_MS = 5200
const HOLD_TO_PAUSE_MS = 260
const TAP_MOVE_TOLERANCE_PX = 10
const SWIPE_DISTANCE_PX = 44
const FOCUS_RING =
  'focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-mathua-blue'

function sentenceList(items: string[]): string {
  if (items.length === 0) return ''
  if (items.length === 1) return items[0]
  if (items.length === 2) return `${items[0]} and ${items[1]}`
  return `${items.slice(0, -1).join(', ')} and ${items[items.length - 1]}`
}

export default function WrappedStoryPlayer({
  payload,
  avatarUrl,
  avatarPreset,
  frameTier,
  onActChange,
  onStartAudio,
  onFinishToCards,
}: WrappedStoryPlayerProps) {
  const slides = useMemo<StorySlide[]>(() => {
    const list: StorySlide[] = []
    const h = payload.headline

    // Slide 0: Warm personal welcome
    list.push({
      id: 'welcome',
      act: 'curiosity',
      kicker: `Mathua Wrapped, ${payload.year}`,
      hook: `Welcome, ${payload.identity.display_name}.`,
      heroValue: `Your ${payload.year}`,
      heroUnit: 'in review',
      detail: `Take a moment to look back at everything you worked through in ${payload.year}. Turn sound on if you want the soundtrack, then step through your highlights.`,
      subDetail: 'Tap the sides to move between slides, or hold to pause.',
      showAvatar: true,
      isWelcome: true,
    })

    // Act 1: Curiosity & anticipation
    const showingUpFacts = [
      h.days_met_daily_goal > 0 ? `${h.days_met_daily_goal} goal days` : '',
      h.longest_streak_days > 0 ? `a ${h.longest_streak_days}-day streak` : '',
      payload.proofs.reasoning_solved > 0
        ? `${payload.proofs.reasoning_solved} ${payload.proofs.reasoning_solved === 1 ? 'proof' : 'proofs'} solved`
        : '',
    ].filter(Boolean)
    list.push({
      id: 'curiosity',
      act: 'curiosity',
      kicker: 'Showing up',
      hook: `${payload.identity.display_name}, here is the year you built.`,
      heroValue: `${h.active_days}`,
      heroUnit: h.active_days === 1 ? 'active day' : 'active days',
      detail:
        payload.personal_headline ||
        `${h.total_attempts.toLocaleString()} problems worked through in ${payload.year}.`,
      subDetail: payload.study_rhythm
        ? `${payload.study_rhythm.chronotype}. ${payload.study_rhythm.chronotype_detail}`
        : `${h.active_answer_minutes.toLocaleString()} minutes spent solving.`,
      caption: showingUpFacts.length > 0 ? `${sentenceList(showingUpFacts)}.` : undefined,
      showAvatar: true,
    })

    // Act 2: Discovery & exploration (domains + consistency)
    if (payload.domains.breakdown.length > 0) {
      const top = payload.domains.breakdown.slice(0, 4)
      const maxAtt = Math.max(1, top[0]?.attempts ?? 1)
      list.push({
        id: 'discovery',
        act: 'discovery',
        kicker: 'Where you spent your time',
        hook: 'These topics pulled you back most.',
        heroValue: domainLabel(payload.domains.top_domain || top[0].domain),
        detail: `Practiced across ${payload.domains.domains_explored} ${payload.domains.domains_explored === 1 ? 'subject' : 'subjects'} with a ${h.longest_streak_days}-day best streak.`,
        bars: top.map((d) => ({
          label: d.label || domainLabel(d.domain),
          value: `${d.mastered_in_year} mastered`,
          pct: Math.max(12, Math.round((d.attempts / maxAtt) * 100)),
        })),
      })
    }

    // Act 3: Personal achievement
    const heroAch =
      payload.achievements?.hardest_concept_mastered ||
      payload.achievements?.greatest_accuracy_gain ||
      payload.achievements?.first_proof_completed
    const achievementFacts = [
      payload.proofs.reasoning_solved > 0
        ? `${payload.proofs.reasoning_solved} ${payload.proofs.reasoning_solved === 1 ? 'proof' : 'proofs'} solved`
        : '',
      payload.fsrs.reviews_completed > 0 ? `${payload.fsrs.reviews_completed} reviews completed` : '',
      h.net_xp > 0 ? `${h.net_xp.toLocaleString()} Net XP` : '',
    ].filter(Boolean)
    list.push({
      id: 'achievement',
      act: 'achievement',
      kicker: 'Standout moment',
      hook: heroAch ? `Your standout moment: ${heroAch.title}.` : 'Steady progress, earned one step at a time.',
      heroValue: heroAch ? heroAch.value : `${h.concepts_mastered}`,
      heroUnit: heroAch ? undefined : h.concepts_mastered === 1 ? 'concept mastered' : 'concepts mastered',
      detail: heroAch
        ? heroAch.detail
        : `${h.net_xp.toLocaleString()} Net XP earned at ${h.accuracy_pct}% accuracy.`,
      subDetail: heroAch
        ? `${h.net_xp.toLocaleString()} Net XP earned at ${h.accuracy_pct}% accuracy.`
        : undefined,
      caption: heroAch
        ? achievementFacts.length > 0
          ? `${sentenceList(achievementFacts)}.`
          : undefined
        : payload.mastery.comeback
          ? `Hardest comeback: ${payload.mastery.comeback.label} (${payload.mastery.comeback.misses_before} tries before it clicked).`
          : achievementFacts.length > 0
            ? `${sentenceList(achievementFacts)}.`
            : undefined,
    })

    // Act 4: Competitive intensity (omitted when private or absent)
    if (
      !payload.competitive.hidden_by_privacy &&
      (payload.competitive.annual_rank > 0 || payload.competitive.league_weeks_competed > 0)
    ) {
      const tierCap = (payload.competitive.peak_league_tier || frameTier).toUpperCase()
      list.push({
        id: 'intensity',
        act: 'intensity',
        kicker: 'On the leaderboard',
        hook:
          payload.competitive.annual_rank > 0 &&
          payload.competitive.top_percentile > 0 &&
          payload.competitive.top_percentile <= 50
            ? `Finished in the top ${payload.competitive.top_percentile}% of learners.`
            : payload.competitive.annual_rank > 0
              ? `Ranked #${payload.competitive.annual_rank} across ${payload.year}.`
              : `Competed across ${payload.competitive.league_weeks_competed} league weeks.`,
        heroValue:
          payload.competitive.annual_rank > 0
            ? `#${payload.competitive.annual_rank}`
            : tierCap,
        heroUnit:
          payload.competitive.annual_rank > 0 ? `${tierCap} league` : 'peak league',
        detail:
          payload.competitive.best_week_xp > 0
            ? `Best week: ${payload.competitive.best_week_xp.toLocaleString()} XP. ${payload.competitive.league_podiums} league ${payload.competitive.league_podiums === 1 ? 'podium' : 'podiums'}.`
            : `${payload.competitive.league_weeks_competed} weeks competed.`,
        caption:
          payload.competitive.titles.length > 0
            ? `Titles earned: ${sentenceList(payload.competitive.titles.slice(0, 3).map((t) => t.label))}.`
            : undefined,
      })
    }

    // Act 5: Reflection & resolution (Mathematical Identity)
    if (payload.archetype) {
      const secondary = payload.archetype.secondary_strengths ?? []
      list.push({
        id: 'reflection',
        act: 'reflection',
        kicker: `Your ${payload.year} style`,
        hook: 'How your work came together.',
        heroValue: payload.archetype.title,
        detail: payload.archetype.tagline,
        subDetail: payload.archetype.evidence,
        caption: secondary.length > 0 ? `Also in your mix: ${sentenceList(secondary.slice(0, 3))}.` : undefined,
        showAvatar: true,
      })
    }

    // Act 6: Optimism about future possibilities (Next Frontier)
    if (payload.frontier) {
      const ready = payload.frontier.ready_concepts.slice(0, 3).map((c) => c.label)
      list.push({
        id: 'optimism',
        act: 'optimism',
        kicker: 'Up next',
        hook: 'Your foundation opened a new frontier.',
        heroValue: payload.frontier.domain_label,
        detail: payload.frontier.explanation,
        caption: ready.length > 0 ? `Ready next: ${sentenceList(ready)}.` : undefined,
      })
    }

    return list
  }, [payload, frameTier])

  const [idx, setIdx] = useState(0)
  const [paused, setPaused] = useState(false)
  const [holding, setHolding] = useState(false)
  const [progress, setProgress] = useState(0)
  const [beatTwo, setBeatTwo] = useState(false)
  const [reducedMotion, setReducedMotion] = useState(false)
  const progressRef = useRef(0)
  const lastIdxRef = useRef(0)
  const holdRef = useRef<{
    pointerId: number
    startX: number
    startY: number
    holdTimer: ReturnType<typeof setTimeout> | null
    holdTriggered: boolean
    moved: boolean
  } | null>(null)

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
    const mq = window.matchMedia('(prefers-reduced-motion: reduce)')
    setReducedMotion(mq.matches)
    const onChange = (e: MediaQueryListEvent) => setReducedMotion(e.matches)
    mq.addEventListener?.('change', onChange)
    return () => mq.removeEventListener?.('change', onChange)
  }, [])

  const active = slides[Math.min(idx, slides.length - 1)] ?? slides[0]
  const look = STORY_LOOKS[active.act]
  const cardFocusRing = look.dark
    ? 'focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-white'
    : FOCUS_RING

  useEffect(() => {
    if (active && onActChange) {
      onActChange(active.act)
    }
  }, [active, onActChange])

  // Two-beat reveal: heading lands first, hero value appears 240ms later.
  useEffect(() => {
    if (reducedMotion) {
      setBeatTwo(true)
      return
    }
    setBeatTwo(false)
    const t = setTimeout(() => setBeatTwo(true), 240)
    return () => clearTimeout(t)
  }, [idx, reducedMotion])

  // Auto-advance progress timer (hold calmly on the welcome slide until the user starts).
  // Progress is preserved across Pause and press-and-hold.
  useEffect(() => {
    if (lastIdxRef.current !== idx) {
      lastIdxRef.current = idx
      progressRef.current = 0
      setProgress(0)
    }
    if (active?.isWelcome) {
      progressRef.current = 100
      setProgress(100)
      return
    }
    if (paused || holding) return
    const start = Date.now()
    const startPct = progressRef.current
    const tick = setInterval(() => {
      const pct = Math.min(100, startPct + ((Date.now() - start) / SLIDE_DURATION_MS) * 100)
      progressRef.current = pct
      setProgress(pct)
      if (pct >= 100) {
        clearInterval(tick)
        if (idx < slides.length - 1) {
          setIdx((i) => Math.min(slides.length - 1, i + 1))
        } else {
          onFinishToCards()
        }
      }
    }, 50)
    return () => clearInterval(tick)
  }, [idx, paused, holding, active?.isWelcome, slides.length, onFinishToCards])

  useEffect(() => () => {
    const activeHold = holdRef.current
    if (activeHold?.holdTimer) clearTimeout(activeHold.holdTimer)
    holdRef.current = null
  }, [])

  // Keyboard navigation inside Play Story
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.target instanceof HTMLInputElement || e.target instanceof HTMLTextAreaElement) return
      if (e.key === 'ArrowRight') {
        if (idx < slides.length - 1) setIdx((i) => i + 1)
        else onFinishToCards()
      } else if (e.key === 'ArrowLeft') {
        setIdx((i) => Math.max(0, i - 1))
      } else if (e.key === ' ') {
        e.preventDefault()
        setPaused((p) => !p)
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [idx, slides.length, onFinishToCards])

  const isInteractiveTarget = (target: EventTarget | null) =>
    target instanceof Element &&
    Boolean(target.closest('button, a, input, textarea, select, label, [role="button"], [role="tab"]'))

  const clearHoldTimer = (state: NonNullable<typeof holdRef.current>) => {
    if (state.holdTimer) {
      clearTimeout(state.holdTimer)
      state.holdTimer = null
    }
  }

  const goNext = () => {
    if (idx < slides.length - 1) setIdx((i) => Math.min(slides.length - 1, i + 1))
    else onFinishToCards()
  }
  const goPrev = () => setIdx((i) => Math.max(0, i - 1))

  const handleCardPointerDown = (e: ReactPointerEvent<HTMLElement>) => {
    if (e.pointerType === 'mouse' && e.button !== 0) return
    if (isInteractiveTarget(e.target)) return
    const state: NonNullable<typeof holdRef.current> = {
      pointerId: e.pointerId,
      startX: e.clientX,
      startY: e.clientY,
      holdTimer: null,
      holdTriggered: false,
      moved: false,
    }
    state.holdTimer = setTimeout(() => {
      if (!state.moved) {
        state.holdTriggered = true
        setHolding(true)
      }
    }, HOLD_TO_PAUSE_MS)
    holdRef.current = state
    try {
      e.currentTarget.setPointerCapture(e.pointerId)
    } catch {
      /* pointer capture is best-effort */
    }
  }

  const handleCardPointerMove = (e: ReactPointerEvent<HTMLElement>) => {
    const state = holdRef.current
    if (!state || state.pointerId !== e.pointerId) return
    if (Math.hypot(e.clientX - state.startX, e.clientY - state.startY) > TAP_MOVE_TOLERANCE_PX) {
      state.moved = true
      if (!state.holdTriggered) clearHoldTimer(state)
    }
  }

  const handleCardPointerUp = (e: ReactPointerEvent<HTMLElement>) => {
    const state = holdRef.current
    if (!state || state.pointerId !== e.pointerId) return
    clearHoldTimer(state)
    holdRef.current = null
    if (state.holdTriggered) {
      setHolding(false)
      return
    }
    const dx = e.clientX - state.startX
    const dy = e.clientY - state.startY
    const distance = Math.hypot(dx, dy)
    if (distance > TAP_MOVE_TOLERANCE_PX && Math.abs(dx) >= SWIPE_DISTANCE_PX && Math.abs(dx) > Math.abs(dy)) {
      if (dx < 0) goNext()
      else goPrev()
      return
    }
    if (state.moved) return
    const rect = e.currentTarget.getBoundingClientRect()
    if (rect.width <= 0) return
    const relativeX = e.clientX - rect.left
    if (relativeX < rect.width / 2) goPrev()
    else goNext()
  }

  const handleCardPointerCancel = (e: ReactPointerEvent<HTMLElement>) => {
    const state = holdRef.current
    if (!state || state.pointerId !== e.pointerId) return
    clearHoldTimer(state)
    if (state.holdTriggered) setHolding(false)
    holdRef.current = null
  }

  if (!active) return null

  const heroSizeClass = active.showAvatar
    ? 'text-[42px] sm:text-[54px]'
    : active.heroValue.length <= 12
      ? 'text-[64px] sm:text-[82px]'
      : 'text-[36px] sm:text-[48px]'

  return (
    <section
      aria-label="Mathua Wrapped story player"
      className="space-y-4 border border-mathua-border bg-mathua-surface px-4 py-5 sm:px-8 sm:py-7"
    >
      {/* Story progress: 44px hit targets with a slim visible bar */}
      <div
        className="mx-auto grid max-w-[500px] gap-0"
        style={{ gridTemplateColumns: `repeat(${slides.length}, minmax(0, 1fr))` }}
      >
        {slides.map((s, i) => {
          const fill = i < idx ? 100 : i === idx ? progress : 0
          return (
            <button
              key={s.id}
              type="button"
              aria-label={`Story slide ${i + 1} of ${slides.length}: ${s.kicker}`}
              onClick={() => setIdx(i)}
              className={`group flex h-11 cursor-pointer items-center px-0.5 ${FOCUS_RING}`}
            >
              <span className="block h-1.5 w-full bg-mathua-border">
                <span
                  className="block h-full bg-mathua-blue transition-[width] duration-75 motion-reduce:transition-none"
                  style={{ width: `${fill}%` }}
                />
              </span>
            </button>
          )
        })}
      </div>

      {/* Centered story theater with swipe on mobile */}
      <div className="flex items-center justify-center gap-3 sm:gap-5">
        <button
          type="button"
          onClick={() => setIdx((i) => Math.max(0, i - 1))}
          disabled={idx <= 0}
          aria-label="Previous story slide"
          className={`hidden h-11 w-11 shrink-0 cursor-pointer items-center justify-center rounded-full border border-mathua-border bg-mathua-bg text-mathua-secondary transition-colors duration-200 hover:border-mathua-blue hover:text-mathua-primary disabled:cursor-default disabled:opacity-30 sm:flex ${FOCUS_RING}`}
        >
          <ChevronLeft size={18} />
        </button>

        <article
          key={active.id}
          className="relative flex min-h-[540px] w-full max-w-[500px] flex-col overflow-hidden border p-5 sm:min-h-[580px] sm:p-8"
          style={{ backgroundColor: look.bg, borderColor: look.rule, color: look.ink, touchAction: 'pan-y', userSelect: 'none' }}
          onPointerDown={handleCardPointerDown}
          onPointerMove={handleCardPointerMove}
          onPointerUp={handleCardPointerUp}
          onPointerCancel={handleCardPointerCancel}
          onLostPointerCapture={handleCardPointerCancel}
        >
          <div className="flex items-center justify-between gap-3">
            <span className="font-mono text-xs font-bold" style={{ color: look.ink }}>
              Mathua
            </span>
            <span className="font-mono text-xs tabular-nums" style={{ color: look.muted }}>
              Slide {idx + 1} of {slides.length}
            </span>
          </div>

          <p
            className="mt-6 max-w-[26ch] text-balance font-serif text-xl leading-snug sm:text-[26px]"
            style={{ color: look.ink }}
          >
            {active.hook}
          </p>

          <div
            className={`my-5 flex-1 space-y-4 transition-all duration-200 ease-out motion-reduce:transition-none ${
              beatTwo ? 'opacity-100 translate-y-0' : 'opacity-0 translate-y-1'
            }`}
          >
            {active.showAvatar && (
              <div className="flex items-center gap-3">
                <LeagueAvatar
                  tier={frameTier}
                  weeklyXp={Math.max(1, payload.headline.net_xp)}
                  seed={payload.identity.username || payload.identity.display_name}
                  name={payload.identity.display_name}
                  size={52}
                  url={avatarUrl}
                  preset={avatarPreset ?? undefined}
                />
                <div className="min-w-0">
                  <p className="truncate text-sm font-medium" style={{ color: look.ink }}>
                    {payload.identity.display_name}
                  </p>
                  <p className="font-mono text-xs" style={{ color: look.muted }}>
                    {payload.identity.username ? `@${payload.identity.username}` : 'Mathua learner'}
                    {payload.identity.level ? `, ${payload.identity.level}` : ''}
                  </p>
                </div>
              </div>
            )}

            {/* One creative highlight: an ink slab behind the slide's main value */}
            <div>
              <p className={`font-serif leading-[1.08] tracking-tight ${heroSizeClass}`}>
                <span
                  className="box-decoration-clone px-2 py-0.5"
                  style={{ backgroundColor: look.accent, color: look.accentInk }}
                >
                  {active.heroValue}
                </span>
              </p>
              {active.heroUnit && (
                <p className="mt-3 font-mono text-sm" style={{ color: look.sub }}>
                  {active.heroUnit}
                </p>
              )}
            </div>

            {active.bars && active.bars.length > 0 && (
              <div className="space-y-3 pt-1">
                {active.bars.map((b) => (
                  <div key={b.label} className="space-y-1.5">
                    <div className="flex items-baseline justify-between gap-2 text-sm">
                      <span style={{ color: look.ink }}>{b.label}</span>
                      <span className="font-mono text-xs" style={{ color: look.muted }}>{b.value}</span>
                    </div>
                    <div className="h-2 w-full" style={{ backgroundColor: look.panel }}>
                      <div
                        className="h-full transition-[width] duration-300 ease-out motion-reduce:transition-none"
                        style={{ width: `${b.pct}%`, backgroundColor: look.ink }}
                      />
                    </div>
                  </div>
                ))}
              </div>
            )}

            <p className="text-[15px] leading-relaxed" style={{ color: look.sub }}>
              {active.detail}
            </p>
            {active.subDetail && (
              <p className="font-mono text-xs leading-relaxed" style={{ color: look.muted }}>
                {active.subDetail}
              </p>
            )}
            {active.caption && (
              <p className="font-mono text-xs leading-relaxed" style={{ color: look.muted }}>
                {active.caption}
              </p>
            )}
          </div>

          <div className="space-y-4">
            {active.isWelcome && slides.length > 1 && (
              <button
                type="button"
                onClick={() => {
                  onStartAudio?.()
                  setIdx(1)
                }}
                className={`inline-flex min-h-[44px] cursor-pointer items-center px-5 py-2.5 font-mono text-xs font-bold transition-opacity duration-200 hover:opacity-90 ${cardFocusRing}`}
                style={{ backgroundColor: look.accent, color: look.accentInk }}
              >
                Start my story
              </button>
            )}
            {idx === slides.length - 1 && (
              <p className="text-xs leading-relaxed" style={{ color: look.sub }}>
                Help more learners find Mathua. Pick a card and share your {payload.year} on the next screen.
              </p>
            )}
            <div className="flex items-center justify-between gap-3 font-mono text-xs" style={{ color: look.muted }}>
              <span>mathua.com/wrapped</span>
              <span>Mathua {payload.year}</span>
            </div>
          </div>
        </article>

        <button
          type="button"
          onClick={() => {
            if (idx < slides.length - 1) setIdx((i) => i + 1)
            else onFinishToCards()
          }}
          aria-label="Next story slide"
          className={`hidden h-11 w-11 shrink-0 cursor-pointer items-center justify-center rounded-full border border-mathua-border bg-mathua-bg text-mathua-secondary transition-colors duration-200 hover:border-mathua-blue hover:text-mathua-primary sm:flex ${FOCUS_RING}`}
        >
          <ChevronRight size={18} />
        </button>
      </div>

      {/* Player controls */}
      <div className="mx-auto flex max-w-[500px] flex-wrap items-center justify-between gap-2 font-mono text-xs text-mathua-secondary">
        <div className="flex flex-wrap items-center gap-1">
          <button
            type="button"
            onClick={() => setPaused((p) => !p)}
            className={`inline-flex min-h-[44px] cursor-pointer items-center gap-1.5 px-2 transition-colors duration-200 hover:text-mathua-primary ${FOCUS_RING}`}
          >
            {paused ? <Play size={13} /> : <Pause size={13} />}
            <span>{paused ? 'Resume' : 'Pause'}</span>
          </button>
          <button
            type="button"
            onClick={() => setIdx(0)}
            className={`inline-flex min-h-[44px] cursor-pointer items-center gap-1 px-2 transition-colors duration-200 hover:text-mathua-primary ${FOCUS_RING}`}
          >
            <RotateCcw size={12} />
            <span>Restart</span>
          </button>
          <span className="inline-flex items-center gap-1 sm:hidden">
            <button
              type="button"
              onClick={() => setIdx((i) => Math.max(0, i - 1))}
              disabled={idx <= 0}
              aria-label="Previous slide"
              className={`flex h-11 w-11 cursor-pointer items-center justify-center border border-mathua-border disabled:cursor-default disabled:opacity-30 ${FOCUS_RING}`}
            >
              <ChevronLeft size={13} />
            </button>
            <button
              type="button"
              onClick={() => {
                if (idx < slides.length - 1) setIdx((i) => i + 1)
                else onFinishToCards()
              }}
              aria-label="Next slide"
              className={`flex h-11 w-11 cursor-pointer items-center justify-center border border-mathua-border ${FOCUS_RING}`}
            >
              <ChevronRight size={13} />
            </button>
          </span>
        </div>
        <button
          type="button"
          onClick={onFinishToCards}
          className={`inline-flex min-h-[44px] cursor-pointer items-center px-1 text-mathua-blue hover:underline ${FOCUS_RING}`}
        >
          {idx >= slides.length - 1 ? 'Explore and share cards' : 'Skip to cards'}
        </button>
      </div>
    </section>
  )
}
