"use client";

import { useMemo, useState } from "react";
import {
  Loader2,
  MoreVertical,
  PanelBottomOpen,
  Pencil,
  Plus,
  Undo2,
  X,
} from "lucide-react";

import { AGENTS_BY_KEY } from "@/lib/agents";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { MobileBackButton } from "@/components/mobile-back-button";
import { StatusIndicator } from "@/components/status-indicator";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet";
import { cn } from "@/lib/utils";
import { deriveSessionStatusPresentation } from "@/lib/session-display-status";
import type { SessionThread } from "@/lib/types";
import {
  canArchiveThread,
  isThreadLabelProminent,
  isThreadUnread,
  threadIndicatorTone,
  threadNeedsAttention,
  threadStateSuffix,
} from "./session-thread-presentation";

interface MobileSessionTopBarProps {
  sessionTitle: string;
  detailButtonLabel: string;
  backTo: string;
  threads: SessionThread[];
  activeThreadId: string | null;
  viewedThreadIds: ReadonlySet<string>;
  nonInteractiveThreadIds?: ReadonlySet<string>;
  onOpenDetails: () => void;
  onActiveThreadChange: (threadId: string) => void;
  onAddThread: () => void;
  onRenameSession?: () => void;
  onRevertThread: (threadId: string) => void;
  onArchiveThread: (threadId: string) => void;
  allowCloseTabs?: boolean;
  archivePendingThreadId: string | null;
}

function threadStatusLabel(status: string): string {
  return deriveSessionStatusPresentation(status as SessionThread["status"]).label;
}

export function MobileSessionTopBar({
  sessionTitle,
  detailButtonLabel,
  backTo,
  threads,
  activeThreadId,
  viewedThreadIds,
  nonInteractiveThreadIds,
  onOpenDetails,
  onActiveThreadChange,
  onAddThread,
  onRenameSession,
  onRevertThread,
  onArchiveThread,
  allowCloseTabs = true,
  archivePendingThreadId,
}: MobileSessionTopBarProps) {
  const [actionsOpen, setActionsOpen] = useState(false);

  const activeThread = useMemo(
    () => threads.find((thread) => thread.id === activeThreadId) ?? null,
    [activeThreadId, threads],
  );
  const canRevert = !!activeThread?.diff;

  return (
    <>
      <div className="sticky top-0 z-20 flex items-center gap-1 border-b border-border bg-background/95 px-2 py-1.5 backdrop-blur supports-[backdrop-filter]:bg-background/85 md:hidden">
        <MobileBackButton to={backTo} label="Back to sessions" />
        <p className="min-w-0 flex-1 truncate text-sm font-medium text-foreground">
          {sessionTitle}
        </p>
        <Button
          type="button"
          size="icon"
          variant="ghost"
          className="size-11 shrink-0 sm:size-11"
          aria-label="Open session actions"
          aria-expanded={actionsOpen}
          onClick={() => setActionsOpen(true)}
        >
          <MoreVertical className="size-5" />
        </Button>
        <Button
          type="button"
          size="icon"
          variant="ghost"
          className="size-11 shrink-0 sm:size-11"
          aria-label={detailButtonLabel}
          aria-controls="session-detail-sheet"
          onClick={onOpenDetails}
        >
          <PanelBottomOpen className="size-5" />
        </Button>
      </div>

      <Sheet open={actionsOpen} onOpenChange={setActionsOpen}>
        <SheetContent
          side="bottom"
          className="md:hidden max-h-[85vh] overflow-y-auto rounded-t-2xl px-0 pb-0 pt-4"
        >
          <SheetHeader className="px-4 text-left">
            <SheetTitle>Session actions</SheetTitle>
            <SheetDescription>
              Tabs, session settings, and current-tab actions.
            </SheetDescription>
          </SheetHeader>

          <div className="mt-4 border-t border-border">
            <section aria-label="Tabs" className="px-4 py-4">
              <div className="mb-3 flex items-center justify-between gap-2">
                <div>
                  <p className="text-sm font-medium text-foreground">Tabs</p>
                  <p className="text-xs text-muted-foreground">Switch or add a conversation lane.</p>
                </div>
                <Badge variant="secondary" className="text-xs">
                  {threads.length}
                </Badge>
              </div>
              <div className="space-y-2">
                {threads.map((thread) => {
                  const agent = AGENTS_BY_KEY[thread.agent_type];
                  const statusLabel = threadStatusLabel(thread.status);
                  const isActive = thread.id === activeThreadId;
                  const isUnread = isThreadUnread(thread, viewedThreadIds);
                  const needsAttention = threadNeedsAttention(thread);
                  const operationalStatus = deriveSessionStatusPresentation(thread.status);
                  const indicatorTone = threadIndicatorTone(operationalStatus, needsAttention);
                  const isLabelProminent = isThreadLabelProminent(thread, { isUnread, isActive });
                  const showArchiveButton = allowCloseTabs && canArchiveThread(thread, threads.length);
                  const isNonInteractive = nonInteractiveThreadIds?.has(thread.id) ?? false;
                  const closeLabel = `Close ${thread.label}${thread.label.toLowerCase().endsWith(" tab") ? "" : " tab"}`;
                  return (
                    <div key={thread.id} className="flex items-center gap-2">
                      <Button
                        type="button"
                        variant="ghost"
                        className={cn(
                          "h-auto flex-1 justify-start rounded-xl border px-3 py-3 text-left",
                          isActive ? "border-primary/30 bg-primary/5" : "border-border bg-background",
                        )}
                        aria-label={`Switch to ${thread.label}${threadStateSuffix(needsAttention, isUnread)}`}
                        disabled={isNonInteractive}
                        onClick={() => {
                          if (isNonInteractive) return;
                          onActiveThreadChange(thread.id);
                          setActionsOpen(false);
                        }}
                      >
                        <div className="flex w-full items-start gap-3">
                          <StatusIndicator
                            tone={indicatorTone}
                            activity={operationalStatus.activity}
                            stateKey={thread.status}
                            className="mt-1.5"
                          />
                          <div className="min-w-0 flex-1">
                            <div className="flex items-center gap-2">
                              {/* Only settled lanes the user has already seen
                                  recede; bolding instead of dimming would
                                  resize the row as soon as it is read. */}
                              <span
                                className={cn(
                                  "truncate text-sm font-medium",
                                  isLabelProminent ? "text-foreground" : "text-muted-foreground",
                                )}
                              >
                                {thread.label}
                              </span>
                              {isActive ? <Badge variant="secondary" className="text-xs">Active</Badge> : null}
                            </div>
                            <p className="truncate text-xs text-muted-foreground">
                              {(agent?.label ?? thread.agent_type)} · {statusLabel}
                            </p>
                          </div>
                        </div>
                      </Button>
                      {showArchiveButton ? (
                        <Button
                          type="button"
                          size="icon"
                          variant="ghost"
                          className="h-10 w-10 rounded-xl border border-border bg-background"
                          aria-label={closeLabel}
                          disabled={archivePendingThreadId === thread.id}
                          onClick={() => {
                            onArchiveThread(thread.id);
                            setActionsOpen(false);
                          }}
                        >
                          {archivePendingThreadId === thread.id ? <Loader2 className="h-4 w-4 animate-spin" /> : <X className="h-4 w-4" />}
                        </Button>
                      ) : null}
                    </div>
                  );
                })}
                <Button
                  type="button"
                  variant="ghost"
                  className="h-11 w-full justify-start rounded-xl border border-dashed border-border bg-background px-3"
                  aria-label="Add agent tab"
                  onClick={() => {
                    onAddThread();
                    setActionsOpen(false);
                  }}
                >
                  <Plus className="mr-2 h-4 w-4" />
                  Add agent tab
                </Button>
              </div>
            </section>

            {onRenameSession ? (
              <section aria-label="Session" className="border-t border-border px-4 py-4">
                <p className="mb-3 text-sm font-medium text-foreground">Session</p>
                <div className="space-y-2">
                  <Button
                    type="button"
                    variant="ghost"
                    className="h-11 w-full justify-start rounded-xl border border-border bg-background px-3"
                    aria-label="Rename session"
                    onClick={() => {
                      onRenameSession();
                      setActionsOpen(false);
                    }}
                  >
                    <Pencil className="mr-2 h-4 w-4" />
                    Rename session
                  </Button>
                </div>
              </section>
            ) : null}

            {activeThread ? (
              <section aria-label="Active tab" className="border-t border-border px-4 py-4">
                <div className="mb-3">
                  <p className="text-sm font-medium text-foreground">Active tab</p>
                  <p className="text-xs text-muted-foreground">
                    {activeThread.label} · {threadStatusLabel(activeThread.status)}
                  </p>
                </div>
                <div className="space-y-2">
                  <Button
                    type="button"
                    variant="ghost"
                    className="h-11 w-full justify-start rounded-xl border border-border bg-background px-3"
                    aria-label="Revert this tab's changes"
                    disabled={!canRevert}
                    onClick={() => {
                      if (!canRevert) return;
                      onRevertThread(activeThread.id);
                      setActionsOpen(false);
                    }}
                  >
                    <Undo2 className="mr-2 h-4 w-4" />
                    Revert this tab&apos;s changes
                  </Button>
                </div>
              </section>
            ) : null}
          </div>
        </SheetContent>
      </Sheet>
    </>
  );
}
