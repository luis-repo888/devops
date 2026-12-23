#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.11"
# dependencies = ["pypinyin>=0.53"]
# ///
"""合并常用词和专业术语，生成可导入百度输入法 Mac 版的词库文件。"""

import re
import sys
from pathlib import Path

from pypinyin import Style, lazy_pinyin

from baidu_dictionary import CharacterTable, load_character_table, load_user_words

PROJECT_DIR = Path(__file__).resolve().parent
WORDS_DIR = PROJECT_DIR / "words"
DIST_DIR = PROJECT_DIR / "dist"
CHINESE_OUTPUT = DIST_DIR / "我的词库-中文.txt"
ENGLISH_OUTPUT = DIST_DIR / "我的词库-英文.txt"

MIN_USE_COUNT = 2
MAX_WORD_LENGTH = 8
# 术语没有使用记录，按用过两次计，排在常用词之后。
TERM_USE_COUNT = 2

# 百度导入时的换算规则：用过 1 次写 55000，用过 n 次写 59998 + n。
SINGLE_USE_WEIGHT = 55000
REPEATED_USE_BASE = 59998
MAX_WEIGHT = 65535

FUNCTION_WORD_EDGE = re.compile(
    "^[的了是在把被和就都也这那我你他不去到有再还很没要让给从对向跟]"
    "|[的了是在把被和就都也这那我你他到吧吗呢啊有要不]$"
)


def read_word_list(name: str) -> list[str]:
    lines = (WORDS_DIR / name).read_text(encoding="utf-8").splitlines()
    words = []
    for line in lines:
        if not line.startswith("#"):
            words.extend(line.split())
    return words


def read_reading_fixes() -> dict[str, tuple[str, ...]]:
    entries = read_word_list("readings.txt")
    fixes = {}
    for word, reading in zip(entries[::2], entries[1::2], strict=True):
        fixes[word] = tuple(reading.split("|"))
    return fixes


def is_common_simplified(word: str) -> bool:
    try:
        word.encode("gb2312")
    except UnicodeEncodeError:
        return False
    return True


def select_common_words(
    table: CharacterTable,
) -> dict[tuple[str, tuple[str, ...]], int]:
    excluded = set(read_word_list("excluded.txt"))
    # 人名表不提交到仓库，克隆下来的副本里没有这个文件。
    if (WORDS_DIR / "excluded-names.txt").exists():
        excluded.update(read_word_list("excluded-names.txt"))

    kept = set(read_word_list("kept.txt"))
    selected: dict[tuple[str, tuple[str, ...]], int] = {}

    for word in load_user_words(table):
        if word.use_count < MIN_USE_COUNT or word.text in excluded:
            continue
        if not 2 <= len(word.text) <= MAX_WORD_LENGTH:
            continue
        if not is_common_simplified(word.text):
            continue
        if FUNCTION_WORD_EDGE.search(word.text) and word.text not in kept:
            continue

        key = (word.text, word.syllables)
        selected[key] = max(selected.get(key, 0), word.use_count)

    return selected


def add_terms(
    selected: dict[tuple[str, tuple[str, ...]], int], table: CharacterTable
) -> int:
    known_words = {text for text, _ in selected}
    known_readings = set()
    for code, syllable in table.syllables.items():
        known_readings.add((table.characters[code], syllable))
    reading_fixes = read_reading_fixes()
    added_count = 0

    for term in read_word_list("terms.txt"):
        if term in known_words:
            continue

        syllables = reading_fixes.get(term)
        if syllables is None:
            syllables = tuple(lazy_pinyin(term, style=Style.NORMAL))

        for character, syllable in zip(term, syllables, strict=True):
            if (character, syllable) not in known_readings:
                raise ValueError(f"unknown reading: {term} {character}({syllable})")

        selected[(term, syllables)] = TERM_USE_COUNT
        known_words.add(term)
        added_count += 1

    return added_count


def convert_to_weight(use_count: int) -> int:
    if use_count == 1:
        return SINGLE_USE_WEIGHT
    return min(REPEATED_USE_BASE + use_count, MAX_WEIGHT)


def write_chinese(selected: dict[tuple[str, tuple[str, ...]], int]) -> None:
    ordered = sorted(selected.items(), key=lambda item: (-item[1], item[0]))
    lines = []
    for (text, syllables), use_count in ordered:
        lines.append(f"{text}({'|'.join(syllables)}) {convert_to_weight(use_count)}")

    content = "\ufeff" + "\r\n".join(lines) + "\r\n"
    CHINESE_OUTPUT.write_bytes(content.encode("utf-16-le"))


def write_english(words: list[str]) -> None:
    weight = convert_to_weight(TERM_USE_COUNT)
    # 百度导入时会静默丢掉含大写字母或数字的英文词。
    lowercase_words = dict.fromkeys(word.lower() for word in words)
    lines = [f"{word}\t{weight}" for word in lowercase_words]
    ENGLISH_OUTPUT.write_text("\n".join(lines) + "\n", encoding="utf-8")


def main() -> int:
    table = load_character_table()
    selected = select_common_words(table)
    common_count = len(selected)
    term_count = add_terms(selected, table)
    english_words = read_word_list("english.txt")

    DIST_DIR.mkdir(exist_ok=True)
    write_chinese(selected)
    write_english(english_words)

    print(f"common words: {common_count}")
    print(f"added terms: {term_count}")
    print(f"english words: {len(set(english_words))}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
