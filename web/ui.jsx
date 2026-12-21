// shadcn/ui, New York v4 (ui.shadcn.com/r/styles/new-york-v4). See shadcn.LICENSE.
// Local variants use semantic headings and allow long registry values to wrap.
export function Card({ className = '', ...props }) {
  return <div data-slot="card" className={`flex min-w-0 flex-col rounded-xl border bg-card text-card-foreground shadow-xs ${className}`} {...props} />
}

export function CardHeader(props) {
  return <div data-slot="card-header" className="flex flex-wrap items-center justify-between gap-3 px-5 py-4" {...props} />
}

export function CardTitle(props) {
  return <h2 data-slot="card-title" className="text-base leading-tight font-semibold tracking-tight" {...props} />
}

export function CardDescription(props) {
  return <p data-slot="card-description" className="mt-1 text-sm text-muted-foreground" {...props} />
}

export function TypographyH1(props) {
  return <h1 className="scroll-m-20 text-3xl font-bold tracking-tight text-balance" {...props} />
}

export function TypographyMuted(props) {
  return <p className="text-sm text-muted-foreground" {...props} />
}

export function Table({ className = '', ...props }) {
  return <div data-slot="table-container" className="relative w-full overflow-x-auto">
    <table data-slot="table" className={`w-full caption-bottom text-sm ${className}`} {...props} />
  </div>
}

export function TableHeader(props) {
  return <thead data-slot="table-header" className="border-y bg-muted/60" {...props} />
}

export function TableBody(props) {
  return <tbody data-slot="table-body" className="[&_tr:last-child]:border-0" {...props} />
}

export function TableRow(props) {
  return <tr data-slot="table-row" className="border-b transition-colors hover:bg-muted/50" {...props} />
}

export function TableHead(props) {
  return <th scope="col" data-slot="table-head" className="h-10 px-3 text-left align-middle text-xs font-medium whitespace-nowrap text-muted-foreground" {...props} />
}

export function TableCell({ className = '', ...props }) {
  return <td data-slot="table-cell" className={`px-3 py-3 align-middle ${className}`} {...props} />
}
