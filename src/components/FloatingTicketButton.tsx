const TICKET_SUBMIT_URL = 'https://chainfuel.tap365.org/ticket-submit'

export default function FloatingTicketButton() {
  return (
    <a
      href={TICKET_SUBMIT_URL}
      className="fixed right-4 z-30 inline-flex items-center rounded-full border border-cyan-400/30 bg-[#0b1220]/92 px-4 py-3 text-sm font-semibold text-cyan-100 shadow-[0_10px_30px_rgba(8,47,73,0.35)] backdrop-blur transition hover:-translate-y-0.5 hover:border-cyan-300/50 hover:bg-[#111a2d] hover:text-white focus:outline-none focus:ring-2 focus:ring-cyan-400/60 focus:ring-offset-2 focus:ring-offset-transparent sm:right-6"
      style={{
        bottom: 'max(calc(var(--safe-area-bottom) + 1rem), calc(var(--input-bar-clearance, 0px) + 1rem))',
      }}
      aria-label="反馈问题，提交工单"
    >
      反馈问题
    </a>
  )
}
