/** Shown on every screen: nothing in this demo talks to a real provider. */
export function Banner({ children }: { children: React.ReactNode }) {
  return (
    <div role="note" data-testid="simulated-banner" className="border-b border-amber-700 bg-amber-100 px-4 py-2 text-center text-sm font-medium text-amber-950">
      {children}
    </div>
  )
}
