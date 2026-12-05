// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Snapshot deletion in the reflink engine: what the index entry goes through,
// what callers find while a deletion is under way, and what goes on at other
// names meanwhile.
//
// A deletion parked at its unlink stands for a slow one. `HeldDeletion` parks
// it there and releases it on request, so the other threads of a test are
// placed by synchronisation and not by sleeping. A caller that has to wait is
// given a bounded time to show that it has not returned; work that must not
// wait is checked against the parked deletion itself.
//
// Deleting needs no clone, so those tests lay the files out by hand and run
// under both clone methods on any filesystem. Cloning tests use
// `copy_file_range`, which works everywhere; one repeats the scenario with
// real FICLONE where the filesystem has it.

use super::test_hooks::{self};
use super::tests::{fs_supports_ficlone, make_engine, unique_root};
use super::Waiting;
use super::*;

use std::io;
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::mpsc::{self, RecvTimeoutError};
use std::sync::{Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

/// How long a caller that must wait is given to show that it does not return.
const MUST_WAIT: Duration = Duration::from_millis(200);
/// How long a thread of a test may take to end. A leaked claim would block
/// its caller for good; the bound turns that into a failure instead of a
/// test that never ends.
const JOIN_LIMIT: Duration = Duration::from_secs(30);
/// How long a caller is given to reach the wait it is supposed to block in.
const AT_WAIT_LIMIT: Duration = Duration::from_secs(10);
/// How long a parked deletion waits for its test before it lets itself go,
/// so that a test which wrongly waits for it fails instead of hanging. Work
/// that must not wait takes milliseconds; a wrong implementation then spends
/// the whole wait before it fails.
const RESCUE_AFTER: Duration = Duration::from_secs(30);

fn join_bounded<T: Send + 'static>(thread: JoinHandle<T>, what: &str) -> T {
    let (done, finished) = mpsc::channel();
    std::thread::spawn(move || done.send(thread.join()).unwrap());
    match finished.recv_timeout(JOIN_LIMIT) {
        Ok(joined) => joined.unwrap_or_else(|payload| std::panic::resume_unwind(payload)),
        Err(_) => panic!("{what} is still blocked after {JOIN_LIMIT:?}"),
    }
}

fn is_not_found<T>(result: &CubecowResult<T>) -> bool {
    matches!(result, Err(CubecowError::NotFound(_)))
}

fn injected(kind: io::ErrorKind) -> io::Error {
    io::Error::new(kind, "injected by the test")
}

/// A fresh engine on `copy_file_range`, which clones on any filesystem.
fn copying_engine(root: &Path) -> Arc<ReflinkEngine> {
    let mut engine = make_engine(root);
    engine.clone_method = CloneMethod::CopyFileRange;
    Arc::new(engine)
}

/// Run `case` against a fresh engine for each clone method.
fn for_each_clone_method(label: &str, case: impl Fn(&Arc<ReflinkEngine>, &Path)) {
    for method in [CloneMethod::Ficlone, CloneMethod::CopyFileRange] {
        let root = unique_root(&format!("delete-{label}"));
        // the local clone method needs a filesystem with reflink; skip it elsewhere
        if method == CloneMethod::Ficlone && !fs_supports_ficlone(&root.join("volumes")) {
            let _ = std::fs::remove_dir_all(&root);
            continue;
        }
        let mut engine = make_engine(&root);
        engine.clone_method = method;
        let engine = Arc::new(engine);
        case(&engine, &root);
        let _ = std::fs::remove_dir_all(&root);
    }
}

/// Lay a volume and snapshots of it into the tree and the index the way the
/// startup scan would find them, without cloning anything. `tag` is what a
/// snapshot's file holds.
fn seed(engine: &ReflinkEngine, origin: &str, snapshots: &[(&str, &[u8])]) -> PathBuf {
    let dir = engine.vol_dir(origin);
    std::fs::create_dir_all(&dir).unwrap();
    std::fs::write(dir.join(origin), b"the volume").unwrap();
    let mut index = engine.name_index.write().unwrap();
    index.insert(origin.to_string(), NameKind::Volume);
    for (name, tag) in snapshots {
        std::fs::write(dir.join(name), tag).unwrap();
        index.insert(
            name.to_string(),
            NameKind::Snapshot {
                origin_volume: origin.to_string(),
            },
        );
    }
    dir
}

/// What a restart would rebuild from the tree.
fn rescan(engine: &ReflinkEngine) -> HashMap<String, NameKind> {
    scan_and_rebuild_index(&engine.volumes_dir).unwrap()
}

fn index_of(engine: &ReflinkEngine) -> HashMap<String, NameKind> {
    engine.name_index.read().unwrap().clone()
}

/// Where a deletion is parked.
#[derive(Clone, Copy)]
enum Parked {
    /// Before its unlink, which then runs for real.
    StillLinked,
    /// After its unlink.
    Unlinked,
    /// Before an unlink that fails.
    UnlinkFails,
}

/// What the thread of a held deletion ends with: the deletion's result, or
/// the panic it was abandoned by.
type DeletionOutcome = Result<CubecowResult<()>, Box<dyn std::any::Any + Send>>;

/// A snapshot deletion on its own thread, parked at its unlink until released.
struct HeldDeletion {
    parked: mpsc::Receiver<()>,
    released: Arc<(Mutex<bool>, Condvar)>,
    /// Set when the deletion had to let itself go because a test was stuck on it.
    rescued: Arc<AtomicBool>,
    /// Signalled when the call has returned.
    done: mpsc::Receiver<()>,
    thread: Option<JoinHandle<DeletionOutcome>>,
}

impl HeldDeletion {
    fn start(engine: &Arc<ReflinkEngine>, name: &str, parked: Parked) -> HeldDeletion {
        let (parked_tx, parked_rx) = mpsc::channel();
        let (done_tx, done_rx) = mpsc::channel();
        let released = Arc::new((Mutex::new(false), Condvar::new()));
        let rescued = Arc::new(AtomicBool::new(false));
        let deleted_on = Arc::clone(engine);
        let deleted_name = name.to_string();
        let wait_for_release = Arc::clone(&released);
        let self_rescue = Arc::clone(&rescued);
        let thread = std::thread::spawn(move || {
            let outcome = catch_unwind(AssertUnwindSafe(|| {
                deleted_on.delete_snapshot_with(&deleted_name, |path| {
                    let removed = match parked {
                        Parked::Unlinked => Some(std::fs::remove_file(path)),
                        _ => None,
                    };
                    parked_tx.send(()).unwrap();
                    // A test that wrongly waits for this deletion must fail,
                    // not hang: give up waiting well after such a test is over.
                    let (flag, wakeup) = &*wait_for_release;
                    let (released, timeout) = wakeup
                        .wait_timeout_while(flag.lock().unwrap(), RESCUE_AFTER, |released| {
                            !*released
                        })
                        .unwrap();
                    if timeout.timed_out() && !*released {
                        self_rescue.store(true, Ordering::SeqCst);
                    }
                    match (removed, parked) {
                        (Some(removed), _) => removed,
                        (_, Parked::UnlinkFails) => Err(injected(io::ErrorKind::Other)),
                        _ => std::fs::remove_file(path),
                    }
                })
            }));
            done_tx.send(()).unwrap();
            outcome
        });
        HeldDeletion {
            parked: parked_rx,
            released,
            rescued,
            done: done_rx,
            thread: Some(thread),
        }
    }

    /// Wait until the deletion is parked.
    fn wait_parked(&self) {
        self.parked
            .recv_timeout(Duration::from_secs(30))
            .expect("the deletion never reached its unlink");
    }

    /// Whether the deletion is still parked.
    fn is_parked(&self) -> bool {
        matches!(
            self.done.recv_timeout(MUST_WAIT),
            Err(RecvTimeoutError::Timeout)
        )
    }

    /// Whether the deletion had to let itself go.
    fn was_rescued(&self) -> bool {
        self.rescued.load(Ordering::SeqCst)
    }

    /// Release the deletion and return what it reported.
    fn finish(mut self) -> CubecowResult<()> {
        let (flag, wakeup) = &*self.released;
        *flag.lock().unwrap() = true;
        wakeup.notify_all();
        join_bounded(self.thread.take().unwrap(), "the held deletion")
            .expect("the deletion thread panicked")
    }
}

/// Whether the engine's claim mutex is free, checked with `try_lock`: a
/// caller that found the name in deletion let go of it before it blocks.
fn claims_released(engine: &ReflinkEngine, limit: Duration) -> bool {
    let deadline = Instant::now() + limit;
    loop {
        if engine.snapshot_deletions.0.try_lock().is_ok() {
            return true;
        }
        if Instant::now() >= deadline {
            return false;
        }
        std::thread::sleep(Duration::from_millis(2));
    }
}

/// A caller of the engine on its own thread.
struct Caller<T> {
    result: mpsc::Receiver<T>,
    waits: mpsc::Receiver<(Waiting, String)>,
    thread: Option<JoinHandle<()>>,
}

impl<T: Send + 'static> Caller<T> {
    fn spawn(call: impl FnOnce() -> T + Send + 'static) -> Caller<T> {
        let (tx, result) = mpsc::channel();
        let (wait_tx, waits) = mpsc::channel();
        let thread = std::thread::spawn(move || {
            let _inbox = test_hooks::wait_inbox(wait_tx);
            tx.send(call()).unwrap()
        });
        Caller {
            result,
            waits,
            thread: Some(thread),
        }
    }

    /// Whether the caller has not returned yet. This alone does not prove
    /// it is blocked in the engine's wait: it could be runnable, or waiting
    /// for a lock. `is_at_wait` is what proves the wait itself.
    fn is_waiting(&self) -> bool {
        matches!(
            self.result.recv_timeout(MUST_WAIT),
            Err(RecvTimeoutError::Timeout)
        )
    }

    /// Whether the caller reached the engine's wait and has not come back
    /// from it: it announced the wait (from inside `wait_for_snapshot_deletion`
    /// or `claim_snapshot_deletion`, just before blocking) and the call has
    /// not returned. A caller that never waits, or one that only queues on a
    /// lock, never announces, so this fails for it.
    fn is_at_wait(&self, about: Waiting, name: &str, engine: &ReflinkEngine) -> bool {
        // the caller announced the wait for this name before blocking, and it
        // let go of the claim mutex: the test can take it, which a caller
        // still holding it before the block would not allow
        let announced = self
            .waits
            .recv_timeout(AT_WAIT_LIMIT)
            .map(|(kind, waited_name)| kind == about && waited_name == name)
            .unwrap_or(false);
        let released = claims_released(engine, AT_WAIT_LIMIT);
        announced && released && self.is_waiting()
    }

    /// Wait for the caller and return what it got.
    fn finish(mut self) -> T {
        join_bounded(self.thread.take().unwrap(), "a caller of the engine");
        self.result.recv().unwrap()
    }
}

#[test]
fn delete_snapshot_removes_the_file_the_entry_and_an_empty_origin_dir() {
    for_each_clone_method("plain", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one"), ("s2", b"two")]);

        // The origin outlives its snapshots: the directory stays.
        engine.delete_snapshot("s1").unwrap();
        assert!(!dir.join("s1").exists());
        assert!(dir.exists());
        assert!(is_not_found(&engine.get_volume_info("s1")));
        assert!(is_not_found(&engine.delete_snapshot("s1")));
        assert_eq!(index_of(engine), rescan(engine));

        // The origin is gone and the last snapshot goes: the directory goes.
        engine.delete_volume("origin").unwrap();
        engine.delete_snapshot("s2").unwrap();
        assert!(!dir.exists());
        assert!(index_of(engine).is_empty());
        assert!(rescan(engine).is_empty());
    });
}

#[test]
fn delete_snapshot_keeps_the_name_when_the_unlink_fails_and_the_retry_finds_it() {
    for_each_clone_method("unlink-fails", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one"), ("s2", b"two")]);
        engine.delete_volume("origin").unwrap();

        let failed = engine.delete_snapshot_with("s1", |_| Err(injected(io::ErrorKind::Other)));
        assert!(matches!(failed, Err(CubecowError::IoError(_))));
        assert_eq!(std::fs::read(dir.join("s1")).unwrap(), b"one");
        // The snapshot is back in full: it can be found, the index says what
        // the tree holds, and the directory was not reaped from under it.
        assert!(engine.get_volume_info("s1").is_ok());
        assert_eq!(index_of(engine), rescan(engine));
        assert!(dir.exists());

        engine.delete_snapshot("s1").unwrap();
        assert!(!dir.join("s1").exists());
        assert!(is_not_found(&engine.get_volume_info("s1")));
        assert_eq!(index_of(engine), rescan(engine));
    });
}

#[test]
fn delete_snapshot_tolerates_a_missing_file_and_a_failed_directory_sync() {
    for_each_clone_method("sync-fails", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one"), ("s2", b"two")]);
        engine.delete_volume("origin").unwrap();

        // The file went missing under the engine. Local xfs keeps the index
        // as the truth and treats the delete as done; the shared namespace
        // checks the tree first and reports the snapshot gone. Both are as
        // before, and either way the entry goes.
        std::fs::remove_file(dir.join("s1")).unwrap();
        let missing = engine.delete_snapshot_with("s1", |_| Err(injected(io::ErrorKind::NotFound)));
        if engine.clone_method == CloneMethod::Ficlone {
            missing.unwrap();
        } else {
            assert!(is_not_found(&missing));
        }
        assert!(is_not_found(&engine.get_volume_info("s1")));

        // The unlink worked and the directory is gone afterwards: as before,
        // the delete is still reported as done (the directory fsync of a
        // missing directory fails with ENOENT and is ignored). A real fsync
        // failure is injected by `delete_snapshot_ignores_a_failed_directory_fsync`.
        engine
            .delete_snapshot_with("s2", |path| {
                std::fs::remove_file(path)?;
                std::fs::remove_dir(&dir)
            })
            .unwrap();
        assert!(is_not_found(&engine.get_volume_info("s2")));
        assert!(index_of(engine).is_empty());
    });
}

#[test]
fn delete_snapshot_answers_for_an_unknown_name_and_a_volume_as_before() {
    for_each_clone_method("errors", |engine, _| {
        seed(engine, "origin", &[("s1", b"one")]);
        assert!(is_not_found(&engine.delete_snapshot("no-such-snapshot")));
        assert!(matches!(
            engine.delete_snapshot("origin"),
            Err(CubecowError::InvalidArg(_))
        ));
    });
}

#[test]
fn a_deletion_abandoned_before_its_unlink_gives_the_snapshot_back() {
    for_each_clone_method("abandoned-before-unlink", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one")]);
        let abandoned = catch_unwind(AssertUnwindSafe(|| {
            let _ = engine.delete_snapshot_with("s1", |_| -> io::Result<()> {
                panic!("injected by the test")
            });
        }));
        assert!(abandoned.is_err());

        assert_eq!(std::fs::read(dir.join("s1")).unwrap(), b"one");
        assert!(engine.get_volume_info("s1").is_ok());
        assert_eq!(index_of(engine), rescan(engine));
        // The name is not left claimed: the next deletion goes through.
        engine.delete_snapshot("s1").unwrap();
        assert!(!dir.join("s1").exists());
    });
}

#[test]
fn a_deletion_abandoned_after_its_unlink_releases_the_name() {
    for_each_clone_method("abandoned-after-unlink", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one")]);
        let abandoned = catch_unwind(AssertUnwindSafe(|| {
            let _ = engine.delete_snapshot_with("s1", |path| -> io::Result<()> {
                std::fs::remove_file(path)?;
                panic!("injected by the test")
            });
        }));
        assert!(abandoned.is_err());

        assert!(!dir.join("s1").exists());
        assert!(is_not_found(&engine.get_volume_info("s1")));
        assert_eq!(index_of(engine), rescan(engine));
        // The name is not left claimed: a caller of that name goes through
        // (a leaked claim would have it wait for good, which `finish` reports).
        let next_on = Arc::clone(engine);
        let next = Caller::spawn(move || next_on.delete_snapshot("s1"));
        assert!(is_not_found(&next.finish()));
        let next_on = Arc::clone(engine);
        let taken = Caller::spawn(move || next_on.create_volume("s1", 4096));
        taken.finish().unwrap();
        engine.delete_volume("s1").unwrap();
    });
}

#[test]
fn a_second_deletion_of_the_snapshot_waits_and_finds_it_gone() {
    for_each_clone_method("second-delete", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one")]);
        let first = HeldDeletion::start(engine, "s1", Parked::StillLinked);
        first.wait_parked();

        let second_on = Arc::clone(engine);
        // the shared mode discovers a name on a miss with a stat first
        let second = Caller::spawn(move || {
            let _ = second_on.get_volume_info("s1");
            second_on.delete_snapshot("s1")
        });
        assert!(
            second.is_at_wait(Waiting::DeletionOfName, "s1", engine),
            "a second deletion waits for the deletion of the name"
        );

        first.finish().unwrap();
        assert!(is_not_found(&second.finish()));
        assert!(!dir.join("s1").exists());
        assert!(engine.name_index.read().unwrap().get("s1").is_none());
    });
}

#[test]
fn a_lookup_of_the_snapshot_waits_and_finds_it_gone() {
    for_each_clone_method("lookup-waits", |engine, _| {
        seed(engine, "origin", &[("s1", b"one")]);
        let deletion = HeldDeletion::start(engine, "s1", Parked::StillLinked);
        deletion.wait_parked();

        let reader = Arc::clone(engine);
        let lookup = Caller::spawn(move || reader.get_volume_info("s1"));
        assert!(
            lookup.is_at_wait(Waiting::DeletionOfName, "s1", engine),
            "a lookup of the name waits on the deletion of the name"
        );

        deletion.finish().unwrap();
        assert!(is_not_found(&lookup.finish()));
    });
}

#[test]
fn callers_waiting_for_a_deletion_find_the_snapshot_when_it_fails() {
    for_each_clone_method("failed-deletion-waiters", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one")]);
        let deletion = HeldDeletion::start(engine, "s1", Parked::UnlinkFails);
        deletion.wait_parked();

        let reader = Arc::clone(engine);
        let lookup = Caller::spawn(move || reader.get_volume_info("s1"));
        let maker = Arc::clone(engine);
        let recreate = Caller::spawn(move || maker.create_volume("s1", 4096));
        assert!(lookup.is_at_wait(Waiting::DeletionOfName, "s1", engine));
        assert!(recreate.is_at_wait(Waiting::DeletionOfName, "s1", engine));

        assert!(matches!(deletion.finish(), Err(CubecowError::IoError(_))));
        assert!(lookup.finish().is_ok());
        assert!(matches!(
            recreate.finish(),
            Err(CubecowError::AlreadyExists(_))
        ));
        assert_eq!(std::fs::read(dir.join("s1")).unwrap(), b"one");
        assert_eq!(index_of(engine), rescan(engine));
    });
}

#[test]
fn other_names_go_on_while_a_snapshot_is_being_deleted() {
    for_each_clone_method("other-names", |engine, _| {
        seed(engine, "origin", &[("dying", b"old"), ("sibling", b"keep")]);
        let deletion = HeldDeletion::start(engine, "dying", Parked::StillLinked);
        deletion.wait_parked();

        // None of this waits for the parked unlink. Were it to, the deletion
        // would let itself go and the two checks below would fail.
        engine.create_volume("fresh", 4096).unwrap();
        engine.delete_snapshot("sibling").unwrap();
        let (listed, _) = engine.list_snapshots("origin", 0, None);
        engine.get_volume_info("fresh").unwrap();
        engine.delete_volume("fresh").unwrap();
        assert!(listed.is_empty());
        assert!(
            deletion.is_parked(),
            "unrelated work must leave the deletion parked"
        );
        assert!(!deletion.was_rescued());

        deletion.finish().unwrap();
        assert_eq!(index_of(engine), rescan(engine));
        assert_eq!(
            index_of(engine).keys().cloned().collect::<Vec<_>>(),
            ["origin"]
        );
    });
}

#[test]
fn a_snapshot_in_deletion_is_left_out_of_its_listing() {
    for_each_clone_method("listing", |engine, _| {
        seed(engine, "origin", &[("dying", b"old"), ("sibling", b"keep")]);
        let deletion = HeldDeletion::start(engine, "dying", Parked::StillLinked);
        deletion.wait_parked();

        let (listed, _) = engine.list_snapshots("origin", 0, None);
        let names: Vec<String> = listed.into_iter().map(|snapshot| snapshot.name).collect();
        assert_eq!(names, ["sibling"]);
        assert!(deletion.is_parked());

        deletion.finish().unwrap();
    });
}

#[test]
fn deleting_the_origin_during_its_last_snapshot_deletion_leaves_no_directory() {
    for_each_clone_method("origin-during", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one")]);
        let deletion = HeldDeletion::start(engine, "s1", Parked::StillLinked);
        deletion.wait_parked();

        // The directory still holds the snapshot's file: the volume goes
        // without it, and the snapshot's deletion reaps the directory after.
        engine.delete_volume("origin").unwrap();
        assert!(deletion.is_parked(), "deleting the volume must not wait");
        assert!(dir.exists());

        deletion.finish().unwrap();
        assert!(!dir.exists());
        assert!(index_of(engine).is_empty());
        assert!(rescan(engine).is_empty());
    });
}

#[test]
fn a_clone_from_the_snapshot_waits_and_fails_cleanly() {
    let root = unique_root("delete-clone-waits");
    let engine = copying_engine(&root);
    seed(&engine, "origin", &[("s1", b"one")]);
    let deletion = HeldDeletion::start(&engine, "s1", Parked::StillLinked);
    deletion.wait_parked();

    let cloner = Arc::clone(&engine);
    let clone = Caller::spawn(move || cloner.create_volume_from_snapshot("s1", "clone"));
    assert!(
        clone.is_at_wait(Waiting::DeletionOfName, "s1", &engine),
        "cloning from the snapshot waits on the deletion of the name"
    );

    deletion.finish().unwrap();
    assert!(is_not_found(&clone.finish()));
    assert!(is_not_found(&engine.get_volume_info("clone")));
    assert!(
        !engine.vol_dir("clone").exists(),
        "no half-made clone is left"
    );
    assert_eq!(index_of(&engine), rescan(&engine));

    std::fs::remove_dir_all(root).unwrap();
}

#[test]
fn recreating_the_name_waits_for_the_deletion_and_keeps_the_new_file() {
    let root = unique_root("delete-recreate");
    let engine = copying_engine(&root);
    let dir = seed(&engine, "origin", &[]);
    let origin = engine.get_volume_info("origin").unwrap();
    assert_eq!(std::fs::read(&origin.device_path).unwrap(), b"the volume");

    for parked in [Parked::StillLinked, Parked::Unlinked] {
        std::fs::write(dir.join("s1"), b"old-generation").unwrap();
        engine.name_index.write().unwrap().insert(
            "s1".to_string(),
            NameKind::Snapshot {
                origin_volume: "origin".to_string(),
            },
        );
        let deletion = HeldDeletion::start(&engine, "s1", parked);
        deletion.wait_parked();

        let maker = Arc::clone(&engine);
        let create =
            Caller::spawn(move || maker.create_snapshot_from_volume("origin", "s1", false));
        assert!(
            create.is_at_wait(Waiting::DeletionOfName, "s1", &engine),
            "taking the name again waits for the deletion of the name"
        );

        deletion.finish().unwrap();
        let recreated = create.finish().unwrap();
        assert_eq!(Path::new(&recreated.device_path), dir.join("s1"));
        // The file is the new snapshot: not the old one, and not removed by
        // the deletion that was under way.
        assert_eq!(
            std::fs::read(&recreated.device_path).unwrap(),
            b"the volume"
        );
        assert!(matches!(
            engine.lookup_existing_name("s1").unwrap(),
            Some(NameKind::Snapshot { .. })
        ));
        assert_eq!(index_of(&engine), rescan(&engine));

        engine.delete_snapshot("s1").unwrap();
        assert!(!dir.join("s1").exists());
    }

    std::fs::remove_dir_all(root).unwrap();
}

#[test]
fn deleting_and_recreating_one_name_at_the_same_time_end_consistently() {
    let root = unique_root("delete-recreate-race");
    let engine = copying_engine(&root);
    let origin = engine.create_volume("origin", 4096).unwrap();
    std::fs::write(&origin.device_path, b"new-generation").unwrap();

    for round in 0..200u32 {
        // The snapshot of the round holds what an earlier generation wrote.
        let old = engine
            .create_snapshot_from_volume("origin", "s", false)
            .unwrap();
        std::fs::write(&old.device_path, b"old-generation").unwrap();

        let start = Arc::new(std::sync::Barrier::new(2));
        let (deleter, creator) = (Arc::clone(&engine), Arc::clone(&engine));
        let (deleter_start, creator_start) = (Arc::clone(&start), Arc::clone(&start));
        let delete = std::thread::spawn(move || {
            deleter_start.wait();
            deleter.delete_snapshot("s")
        });
        let create = std::thread::spawn(move || {
            creator_start.wait();
            if round % 2 == 1 {
                std::thread::sleep(Duration::from_micros(300));
            }
            creator.create_snapshot_from_volume("origin", "s", false)
        });
        delete.join().unwrap().unwrap();
        match create.join().unwrap() {
            Ok(recreated) => {
                // The deletion was over before the name was free to take.
                assert_eq!(
                    std::fs::read(&recreated.device_path).unwrap(),
                    b"new-generation"
                );
                engine.delete_snapshot("s").unwrap();
            }
            // The deletion came after the name was asked for, and removed
            // what it found there.
            Err(CubecowError::AlreadyExists(_)) => {
                assert!(!Path::new(&old.device_path).exists());
            }
            Err(other) => panic!("round {round}: unexpected outcome: {other}"),
        }
        assert!(engine.name_index.read().unwrap().get("s").is_none());
    }

    std::fs::remove_dir_all(root).unwrap();
}

#[test]
fn recreating_a_deleted_name_under_ficlone_keeps_the_new_file() {
    let root = unique_root("delete-recreate-ficlone");
    if !fs_supports_ficlone(&root.join("volumes")) {
        eprintln!("[skip] tmpdir does not support FICLONE");
        let _ = std::fs::remove_dir_all(&root);
        return;
    }
    let engine = Arc::new(make_engine(&root));
    let origin = engine.create_volume("origin", 4096).unwrap();
    std::fs::write(&origin.device_path, b"old-generation").unwrap();
    let old = engine
        .create_snapshot_from_volume("origin", "s1", false)
        .unwrap();
    assert_eq!(std::fs::read(&old.device_path).unwrap(), b"old-generation");
    std::fs::write(&origin.device_path, b"new-generation").unwrap();

    for parked in [Parked::StillLinked, Parked::Unlinked] {
        std::fs::write(&old.device_path, b"old-generation").unwrap();
        engine.name_index.write().unwrap().insert(
            "s1".to_string(),
            NameKind::Snapshot {
                origin_volume: "origin".to_string(),
            },
        );
        let deletion = HeldDeletion::start(&engine, "s1", parked);
        deletion.wait_parked();

        let maker = Arc::clone(&engine);
        let create =
            Caller::spawn(move || maker.create_snapshot_from_volume("origin", "s1", false));
        assert!(create.is_at_wait(Waiting::DeletionOfName, "s1", &engine));

        deletion.finish().unwrap();
        let recreated = create.finish().unwrap();
        assert_eq!(
            Path::new(&recreated.device_path),
            Path::new(&old.device_path)
        );
        assert_eq!(
            std::fs::read(&recreated.device_path).unwrap(),
            b"new-generation"
        );
        assert_eq!(
            std::fs::read(&origin.device_path).unwrap(),
            b"new-generation"
        );

        engine.delete_snapshot("s1").unwrap();
    }

    std::fs::remove_dir_all(root).unwrap();
}

#[test]
fn two_deletions_under_a_dead_origin_leave_the_directory_to_the_last_one() {
    for_each_clone_method("last-deletion-reaps", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one"), ("s2", b"two")]);
        let first = HeldDeletion::start(engine, "s1", Parked::StillLinked);
        first.wait_parked();
        let second = HeldDeletion::start(engine, "s2", Parked::StillLinked);
        second.wait_parked();

        // The volume goes while both files are still in its directory: a
        // snapshot in deletion keeps the directory exactly as a live one does.
        engine.delete_volume("origin").unwrap();
        assert!(dir.exists());

        // The first deletion to finish finds the other snapshot still under
        // the dead origin, as an entry in deletion, and leaves the directory.
        first.finish().unwrap();
        assert!(!dir.join("s1").exists());
        assert_eq!(std::fs::read(dir.join("s2")).unwrap(), b"two");
        assert!(
            dir.exists(),
            "the directory outlives the deletion still under way"
        );

        // The last one takes it.
        second.finish().unwrap();
        assert!(!dir.exists());
        assert!(index_of(engine).is_empty());
        assert!(rescan(engine).is_empty());
    });
}

#[test]
fn the_snapshot_count_metric_follows_the_index_entry() {
    let root = unique_root("delete-metric");
    let engine = copying_engine(&root);
    let count = |engine: &ReflinkEngine| engine.metrics.get(METRIC_SNAPSHOT_COUNT);

    engine.create_volume("origin", 4096).unwrap();
    engine
        .create_snapshot_from_volume("origin", "s1", false)
        .unwrap();
    engine
        .create_snapshot_from_volume("origin", "s2", false)
        .unwrap();
    assert_eq!(count(&engine), 2);

    // Parked at its unlink, the entry is still the snapshot's, and so is its count.
    let deletion = HeldDeletion::start(&engine, "s1", Parked::StillLinked);
    deletion.wait_parked();
    assert_eq!(count(&engine), 2);
    deletion.finish().unwrap();
    assert_eq!(count(&engine), 1, "one finished deletion, one decrement");

    // A deletion that fails puts the snapshot back: nothing is decremented,
    // and the retry then decrements once.
    let failed = engine.delete_snapshot_with("s2", |_| Err(injected(io::ErrorKind::Other)));
    assert!(matches!(failed, Err(CubecowError::IoError(_))));
    assert_eq!(count(&engine), 1);
    engine.delete_snapshot("s2").unwrap();
    assert_eq!(count(&engine), 0);
    assert!(is_not_found(&engine.delete_snapshot("s2")));
    assert_eq!(
        count(&engine),
        0,
        "saturating: a name that is gone costs nothing"
    );

    // A deletion abandoned by a panic settles to what the tree holds.
    engine
        .create_snapshot_from_volume("origin", "s3", false)
        .unwrap();
    assert_eq!(count(&engine), 1);
    let abandoned = catch_unwind(AssertUnwindSafe(|| {
        let _ = engine.delete_snapshot_with("s3", |path| -> io::Result<()> {
            std::fs::remove_file(path)?;
            panic!("injected by the test")
        });
    }));
    assert!(abandoned.is_err());
    assert_eq!(count(&engine), 0);
    engine
        .create_snapshot_from_volume("origin", "s4", false)
        .unwrap();
    assert_eq!(count(&engine), 1);
    let abandoned = catch_unwind(AssertUnwindSafe(|| {
        let _ = engine.delete_snapshot_with("s4", |_| -> io::Result<()> {
            panic!("injected by the test")
        });
    }));
    assert!(abandoned.is_err());
    assert_eq!(count(&engine), 1, "given back by the abandonment, not lost");
    engine.delete_snapshot("s4").unwrap();
    assert_eq!(count(&engine), 0);

    std::fs::remove_dir_all(root).unwrap();
}

#[test]
fn settling_for_an_abandoned_deletion_survives_a_poisoned_index() {
    let root = unique_root("delete-poisoned-index");
    let engine = copying_engine(&root);
    let dir = seed(&engine, "origin", &[("s1", b"one")]);

    // Another thread panics while holding the writer lock.
    let poisoned = catch_unwind(AssertUnwindSafe(|| {
        let _guard = engine.name_index.write().unwrap();
        panic!("injected by the test");
    }));
    assert!(poisoned.is_err());
    assert!(engine.name_index.write().is_err());

    // The settle of an abandoned deletion runs while a panic is unwound: it
    // must not panic in its turn (that would abort), whatever the index is in.
    engine.settle_snapshot_deletion_unwinding("s1", "origin", true);
    engine.release_snapshot_deletion("s1");
    assert_eq!(std::fs::read(dir.join("s1")).unwrap(), b"one");

    // The same settle through the ordinary path still refuses the poisoned lock.
    let refused = catch_unwind(AssertUnwindSafe(|| {
        engine.settle_snapshot_deletion("s1", "origin", true);
    }));
    assert!(refused.is_err());

    std::fs::remove_dir_all(root).unwrap();
}

/// Counts the calls the injected hooks got, so a test can tell a hook that
/// never ran from one that ran.
static FS_SYNC_CALLS: AtomicU64 = AtomicU64::new(0);

/// Fails the fsync of the origin directory (`<root>/volumes/origin`).
fn fail_the_origin_dir_fsync(path: &Path) -> io::Result<()> {
    if path.file_name().map(|n| n == "origin").unwrap_or(false) {
        FS_SYNC_CALLS.fetch_add(1, Ordering::SeqCst);
        return Err(io::Error::from_raw_os_error(libc::EIO));
    }
    Ok(())
}

/// Fails only the fsync of the volumes directory (`<root>/volumes`).
fn fail_the_volumes_dir_fsync(path: &Path) -> io::Result<()> {
    if path.file_name().map(|n| n == "volumes").unwrap_or(false) {
        FS_SYNC_CALLS.fetch_add(1, Ordering::SeqCst);
        return Err(io::Error::from_raw_os_error(libc::EIO));
    }
    Ok(())
}

#[test]
fn delete_snapshot_ignores_a_failed_directory_fsync() {
    for_each_clone_method("fsync-fails", |engine, _| {
        let dir = seed(engine, "origin", &[("s1", b"one")]);
        engine.delete_volume("origin").unwrap();

        // The fsync of the origin directory really fails, with the file
        // unlinked and the directory still there. The contract is best
        // effort (fsync_dir's doc): the delete is reported as done.
        FS_SYNC_CALLS.store(0, Ordering::SeqCst);
        test_hooks::fail_fsync(fail_the_origin_dir_fsync);
        engine.delete_snapshot("s1").unwrap();
        test_hooks::clear_fsync_failure();
        assert_eq!(
            FS_SYNC_CALLS.load(Ordering::SeqCst),
            1,
            "the injected fsync was never reached"
        );
        assert!(!dir.join("s1").exists());
        // the origin was deleted before, so there is no directory to keep
        assert!(!dir.exists());
        assert!(is_not_found(&engine.get_volume_info("s1")));
        assert_eq!(index_of(engine), rescan(engine));

        // The same failure on the fsync of the volumes directory after the
        // last snapshot under a dead origin was reaped.
        engine.create_volume("origin", 4096).unwrap();
        engine
            .create_snapshot_from_volume("origin", "s2", false)
            .unwrap();
        engine.delete_volume("origin").unwrap();
        FS_SYNC_CALLS.store(0, Ordering::SeqCst);
        test_hooks::fail_fsync(fail_the_volumes_dir_fsync);
        engine.delete_snapshot("s2").unwrap();
        test_hooks::clear_fsync_failure();
        assert_eq!(
            FS_SYNC_CALLS.load(Ordering::SeqCst),
            1,
            "the fsync of the volumes directory was never reached"
        );
        assert!(!dir.exists());
        assert!(index_of(engine).is_empty());
    });
}

#[test]
fn one_directory_fsync_does_one_sync() {
    use std::sync::atomic::AtomicUsize;

    static CALLS: AtomicUsize = AtomicUsize::new(0);
    fn counting_sync(path: &Path) -> io::Result<()> {
        // count only the fsync of the origin directory of this test, so that
        // parallel tests and the volumes-directory fsync cannot change the count
        if path.file_name().map(|n| n == "origin").unwrap_or(false) {
            CALLS.fetch_add(1, Ordering::SeqCst);
        }
        std::fs::File::open(path)?.sync_all()
    }
    fn failing(_: &Path) -> io::Result<()> {
        Err(io::Error::from_raw_os_error(libc::EIO))
    }

    let root = unique_root("delete-fsync-count");
    let engine = copying_engine(&root);
    engine.create_volume("origin", 4096).unwrap();
    engine
        .create_snapshot_from_volume("origin", "s1", false)
        .unwrap();

    // with a hook that really syncs, the deletion's origin directory is
    // synced exactly once (the origin is alive, so there is no reap)
    CALLS.store(0, Ordering::SeqCst);
    test_hooks::fail_fsync(counting_sync);
    engine.delete_snapshot("s1").unwrap();
    test_hooks::clear_fsync_failure();
    assert_eq!(
        CALLS.load(Ordering::SeqCst),
        1,
        "one fsync_dir does exactly one sync_all"
    );

    // the volumes directory after a reap is a second, separate fsync_dir
    engine
        .create_snapshot_from_volume("origin", "s4", false)
        .unwrap();
    engine.delete_volume("origin").unwrap();
    CALLS.store(0, Ordering::SeqCst);
    test_hooks::fail_fsync(counting_sync);
    engine.delete_snapshot("s4").unwrap();
    test_hooks::clear_fsync_failure();
    // only the origin directory is counted, and it is synced exactly once
    assert_eq!(
        CALLS.load(Ordering::SeqCst),
        1,
        "one sync per fsync_dir, the reap's included"
    );

    // without a hook the plain path runs, and the counting hook is not called
    // (the shared mode reaped the origin above, so it is made again)
    engine.create_volume("origin", 4096).unwrap();
    engine
        .create_snapshot_from_volume("origin", "s2", false)
        .unwrap();
    CALLS.store(0, Ordering::SeqCst);
    engine.delete_snapshot("s2").unwrap();
    assert_eq!(
        CALLS.load(Ordering::SeqCst),
        0,
        "no hook installed, no hook call"
    );

    // a failing hook replaces the sync, it does not add one
    engine
        .create_snapshot_from_volume("origin", "s3", false)
        .unwrap();
    CALLS.store(0, Ordering::SeqCst);
    test_hooks::fail_fsync(failing);
    engine.delete_snapshot("s3").unwrap();
    test_hooks::clear_fsync_failure();
    assert_eq!(
        CALLS.load(Ordering::SeqCst),
        0,
        "the hook replaces sync_all"
    );

    std::fs::remove_dir_all(root).unwrap();
}

#[test]
fn other_names_go_on_while_the_volumes_dir_fsync_is_blocked() {
    // the fsync of the volumes directory, when a test installs this hook on
    // the calling thread, blocks that thread until the test lets it go
    static BLOCKED: AtomicBool = AtomicBool::new(false);
    static GATE: Mutex<Option<mpsc::Receiver<()>>> = Mutex::new(None);
    fn blocking_hook(path: &Path) -> io::Result<()> {
        if path.file_name().map(|n| n == "volumes").unwrap_or(false) {
            BLOCKED.store(true, Ordering::SeqCst);
            let gate = GATE.lock().unwrap().take();
            if let Some(released) = gate {
                let _ = released.recv_timeout(Duration::from_secs(30));
            }
            return Ok(());
        }
        std::fs::File::open(path)?.sync_all()
    }

    let root = unique_root("delete-fsync-blocked");
    let engine = copying_engine(&root);
    engine.create_volume("origin", 4096).unwrap();
    engine
        .create_snapshot_from_volume("origin", "s1", false)
        .unwrap();
    engine.create_volume("tpl", 4096).unwrap();
    engine
        .create_snapshot_from_volume("tpl", "tplsnap", false)
        .unwrap();
    // the volume goes while the hook is not installed anywhere
    engine.delete_volume("origin").unwrap();

    let (release_tx, release_rx) = mpsc::channel();
    *GATE.lock().unwrap() = Some(release_rx);
    BLOCKED.store(false, Ordering::SeqCst);

    // the last snapshot under a dead origin: its settle reaps, and the fsync of
    // the volumes directory blocks the deleting thread inside the hook
    let deleter = {
        let engine = Arc::clone(&engine);
        thread::spawn(move || {
            test_hooks::fail_fsync(blocking_hook);
            let result = engine.delete_snapshot("s1");
            test_hooks::clear_fsync_failure();
            result
        })
    };
    let deadline = Instant::now() + Duration::from_secs(10);
    while !BLOCKED.load(Ordering::SeqCst) {
        assert!(
            Instant::now() < deadline,
            "the volumes-dir fsync was never reached"
        );
        thread::sleep(Duration::from_millis(2));
    }
    assert!(
        !deleter.is_finished(),
        "the deletion returned although its fsync is blocked"
    );

    // other names go on, on another thread, while that fsync is blocked, and
    // every one of the calls succeeds
    let other = {
        let engine = Arc::clone(&engine);
        thread::spawn(move || {
            let volume = engine
                .create_volume_from_snapshot("tplsnap", "sb")
                .expect("create_volume_from_snapshot on another name");
            drop(volume);
            engine
                .get_volume_info("sb")
                .expect("get_volume_info on another name");
            engine
                .create_snapshot_from_volume("sb", "snap", false)
                .expect("create_snapshot_from_volume on another name");
            engine
                .delete_snapshot("snap")
                .expect("delete_snapshot on another name");
            engine
                .delete_volume("sb")
                .expect("delete_volume on another name");
        })
    };
    other.join().unwrap();

    // let the fsync finish; the deletion completes
    let _ = release_tx.send(());
    deleter.join().unwrap().unwrap();
    assert!(index_of(&engine).keys().all(|k| k != "s1"));

    std::fs::remove_dir_all(root).unwrap();
}
