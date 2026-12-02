import { useState } from 'react';
import { canEditPaddingBefore, displayTitle, type Recording } from '@/api/recordings';
import { Button, Dialog } from '@/components';
import { MinutesField, toMin } from './PaddingFields';

/** Edit a scheduled recording's padding, or (once it has started) only its end padding. */
export function RecordingPaddingDialog({
  recording,
  saving,
  onClose,
  onSave,
}: {
  recording: Recording;
  saving?: boolean;
  onClose: () => void;
  onSave: (patch: { paddingBeforeSeconds?: number; paddingAfterSeconds: number }) => void;
}) {
  const beforeEditable = canEditPaddingBefore(recording);
  const [b, setB] = useState(toMin(recording.paddingBeforeSeconds));
  const [a, setA] = useState(toMin(recording.paddingAfterSeconds));
  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onClose()}
      title="Recording padding"
      description={displayTitle(recording)}
      size="sm"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            loading={saving}
            onClick={() =>
              onSave(
                beforeEditable
                  ? { paddingBeforeSeconds: b * 60, paddingAfterSeconds: a * 60 }
                  : { paddingAfterSeconds: a * 60 },
              )
            }
          >
            Save
          </Button>
        </>
      }
    >
      <div className="flex flex-wrap gap-4">
        <MinutesField
          label="Start early"
          value={b}
          onChange={setB}
          disabled={!beforeEditable}
          hint={beforeEditable ? undefined : 'Already started'}
        />
        <MinutesField label="End late" value={a} onChange={setA} />
      </div>
    </Dialog>
  );
}
