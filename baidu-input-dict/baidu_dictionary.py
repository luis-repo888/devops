"""读取百度输入法 Mac 版的内置字表和用户词库。"""

import struct
from collections import Counter
from dataclasses import dataclass
from itertools import pairwise
from pathlib import Path

from pypinyin import Style, pinyin

SYSTEM_DICTIONARY = Path(
    "/Library/Input Methods/BaiduIM.app/Contents/Resources/raw/immutable/cz5.bin"
)
USER_DICTIONARY = (
    Path.home() / "Library/Application Support/BaiduInput/userdict/usr3user.bin"
)

# 单字表：每项 4 字节，前 2 字节是 Unicode，按拼音音节排序。
CHARACTER_TABLE_OFFSET = 0xDD8
FIRST_CHARACTER_CODE = 0x60
LAST_CHARACTER_CODE = 0x6388
# 音节索引：每项 2 字节，是该音节第一个字的编号。
SYLLABLE_INDEX_OFFSET = 0x170

# 用户词里的字母和符号存成 ASCII + 1。
LETTER_CODES = range(0x21, 0x80)

USER_RECORDS_OFFSET = 0x4000
RECORD_HEADER_SIZE = 4
TIMESTAMP_SIZE = 4
MAX_WORD_LENGTH = 32
MAX_USE_COUNT = 20000
MIN_TIMESTAMP = 1420000000
MAX_TIMESTAMP = 1830000000


@dataclass(frozen=True)
class UserWord:
    text: str
    syllables: tuple[str, ...]
    use_count: int


class CharacterTable:
    def __init__(self, content: bytes) -> None:
        self.characters: dict[int, str] = {}
        self.syllables: dict[int, str] = {}
        self._load_characters(content)
        self._load_syllables(content)

    def _load_characters(self, content: bytes) -> None:
        for code in range(FIRST_CHARACTER_CODE, LAST_CHARACTER_CODE + 1):
            offset = CHARACTER_TABLE_OFFSET + 4 * code
            self.characters[code] = chr(struct.unpack_from("<H", content, offset)[0])

    def _load_syllables(self, content: bytes) -> None:
        # 文件里没有音节名，用同一音节内多数字的读音反推。
        starts = [FIRST_CHARACTER_CODE]
        offset = SYLLABLE_INDEX_OFFSET

        while starts[-1] < LAST_CHARACTER_CODE:
            start = struct.unpack_from("<H", content, offset)[0]
            offset += 2
            if start < starts[-1]:
                break
            if start > starts[-1]:
                starts.append(start)

        starts.append(LAST_CHARACTER_CODE + 1)
        for start, end in pairwise(starts):
            votes: Counter[str] = Counter()
            for code in range(start, min(end, LAST_CHARACTER_CODE + 1)):
                votes.update(read_all_pinyin(self.characters[code]))
            if not votes:
                continue

            syllable = votes.most_common(1)[0][0]
            for code in range(start, end):
                self.syllables[code] = syllable


def read_all_pinyin(character: str) -> list[str]:
    readings = pinyin(character, style=Style.NORMAL, heteronym=True, errors="ignore")
    return readings[0] if readings else []


def load_character_table() -> CharacterTable:
    return CharacterTable(SYSTEM_DICTIONARY.read_bytes())


def load_user_words(table: CharacterTable) -> list[UserWord]:
    """只返回纯汉字词；含字母、符号和内部引用的记录跳过。"""
    content = USER_DICTIONARY.read_bytes()
    words = []
    offset = USER_RECORDS_OFFSET

    while offset < len(content) - RECORD_HEADER_SIZE - TIMESTAMP_SIZE:
        length = content[offset]
        record_size = RECORD_HEADER_SIZE + 2 * length + TIMESTAMP_SIZE
        if not is_user_record(content, offset, record_size):
            offset += 1
            continue

        use_count = struct.unpack_from("<H", content, offset + 2)[0]
        codes = struct.unpack_from(f"<{length}H", content, offset + RECORD_HEADER_SIZE)
        # 记录前的链接字段可能凑巧像记录头；出现无效编号说明错位，逐字节重新对齐。
        if not all(code in table.characters or code in LETTER_CODES for code in codes):
            offset += 1
            continue

        offset += record_size
        if all(code in table.syllables for code in codes):
            text = "".join(table.characters[code] for code in codes)
            syllables = tuple(table.syllables[code] for code in codes)
            words.append(UserWord(text, syllables, use_count))

    return words


def is_user_record(content: bytes, offset: int, record_size: int) -> bool:
    length = content[offset]
    if not 1 <= length <= MAX_WORD_LENGTH or not content[offset + 1] & 0x80:
        return False
    if offset + record_size > len(content):
        return False

    use_count = struct.unpack_from("<H", content, offset + 2)[0]
    timestamp_offset = offset + record_size - TIMESTAMP_SIZE
    timestamp = struct.unpack_from("<I", content, timestamp_offset)[0]
    return use_count < MAX_USE_COUNT and MIN_TIMESTAMP < timestamp < MAX_TIMESTAMP
